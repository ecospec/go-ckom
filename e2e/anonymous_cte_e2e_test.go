//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

type cteStartRecorder struct {
	statements []string
}

func (r *cteStartRecorder) Start(_ context.Context, event ckom.QueryStart) ckom.QueryScope {
	r.statements = append(r.statements, event.UnsafeStatement)
	return ckom.QueryScope{}
}

func cteCreateTemporary(t *testing.T, session *ckom.Session, table ckom.AnyTable) {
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

func TestAnonymousCTE(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u, p, w := usersTable, petsTable, webEventsTable
		petCount := ckom.As(fn.CountOf(p.ID), "pet_count")
		petQuery := ckom.From(p.Table).Select(p.OwnerID, petCount).GroupBy(p.OwnerID)
		petTotals := ckom.NewAnonymousCTE(petQuery)
		owner, pets := ckom.DerivedCol(petTotals, p.OwnerID), ckom.DerivedCol(petTotals, petCount)

		baseUsers := ckom.From(u.Table)
		eventCount := ckom.As(fn.CountOf(w.EventID), "events")
		eventQuery := ckom.From(w.Table).Select(w.UserID, eventCount).GroupBy(w.UserID)
		allEvents := ckom.NewAnonymousCTE(eventQuery)
		oneUserEvents := ckom.NewAnonymousCTE(eventQuery.Where(ckom.Eq(w.UserID, 1)))

		t.Run("single_cte", func(t *testing.T) {
			top, err := ckom.FromCTE(petTotals).OrderBy(ckom.Desc(pets), ckom.Asc(owner)).Limit(3).
				Select2(owner, pets).All(t.Context(), client)
			want := []ckom.Row2[int32, uint64]{{V1: 1, V2: 2}, {V1: 2, V2: 2}, {V1: 3, V2: 2}}
			if err != nil || !slices.Equal(top, want) {
				t.Fatalf("top pet totals = %+v, want %+v (error: %v)", top, want, err)
			}
		})

		t.Run("inner_join", func(t *testing.T) {
			rows, err := baseUsers.With(petTotals).InnerJoin(petTotals, ckom.EqExpr(u.ID, owner)).
				OrderBy(ckom.Asc(u.ID)).Limit(3).Select3(u.ID, u.Name, pets).All(t.Context(), client)
			want := []ckom.Row3[int32, string, uint64]{
				{V1: 1, V2: "alice", V3: 2}, {V1: 2, V2: "bob", V3: 2}, {V1: 3, V2: "charlie", V3: 2},
			}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("joined pet totals = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("chained_ctes", func(t *testing.T) {
			userSlice := ckom.NewAnonymousCTE(baseUsers.Select(u.ID, u.Name).Where(ckom.Lte(u.ID, 5)))
			id, name := ckom.DerivedCol(userSlice, u.ID), ckom.DerivedCol(userSlice, u.Name)
			eventUser, events := ckom.DerivedCol(allEvents, w.UserID), ckom.DerivedCol(allEvents, eventCount)
			query := ckom.FromCTE(userSlice).With(userSlice, allEvents).InnerJoin(allEvents, ckom.EqExpr(id, eventUser)).
				OrderBy(ckom.Asc(id)).Select3(id, name, events)
			compiled, err := query.ToSQL()
			if err != nil || compiled.Metadata.RootSourceName != "__cte_1" ||
				len(compiled.Metadata.Joins) != 1 || compiled.Metadata.Joins[0].SourceAlias != "__cte_2" {
				t.Fatalf("chained CTE metadata = %+v (error: %v)", compiled.Metadata, err)
			}
			rows, err := query.All(t.Context(), client)
			if err != nil || len(rows) != 5 {
				t.Fatalf("chained CTE rows = %+v, want 5 rows (error: %v)", rows, err)
			}
			for i, row := range rows {
				if row.V1 != int32(i+1) || row.V3 != 20 {
					t.Errorf("row %d = %+v, want ID %d with 20 events", i, row, i+1)
				}
			}
		})

		t.Run("in_subquery", func(t *testing.T) {
			lowIDs := ckom.NewAnonymousCTE(baseUsers.Select(u.ID).Where(ckom.Lte(u.ID, 5)))
			subquery := ckom.FromCTE(lowIDs).Select(ckom.DerivedCol(lowIDs, u.ID))
			count, err := ckom.From(w.Table).Where(ckom.InSubquery(w.UserID, subquery)).
				Select1(fn.CountOf(w.EventID)).One(t.Context(), client)
			if err != nil || count != 100 {
				t.Fatalf("event count = %d, want 100 (error: %v)", count, err)
			}
		})

		t.Run("mixed_named_and_anonymous", func(t *testing.T) {
			named := ckom.NewCTE("user_slice", baseUsers.Select(u.ID, u.Name).Where(ckom.Eq(u.ID, 1)))
			id := ckom.DerivedCol(named, u.ID)
			rows, err := ckom.FromCTE(named).With(named, oneUserEvents).
				InnerJoin(oneUserEvents, ckom.EqExpr(id, ckom.DerivedCol(oneUserEvents, w.UserID))).
				Select3(id, ckom.DerivedCol(named, u.Name), ckom.DerivedCol(oneUserEvents, eventCount)).All(t.Context(), client)
			want := []ckom.Row3[int32, string, uint64]{{V1: 1, V2: "alice", V3: 20}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("mixed CTE rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("nested_ctes", func(t *testing.T) {
			first := ckom.NewAnonymousCTE(baseUsers.Select(u.ID, u.Tier).Where(ckom.Lte(u.ID, 50)))
			firstID, firstTier := ckom.DerivedCol(first, u.ID), ckom.DerivedCol(first, u.Tier)
			second := ckom.NewAnonymousCTE(ckom.FromCTE(first).Select(firstID, firstTier).Where(ckom.Lte(firstID, 5)))
			secondID, secondTier := ckom.DerivedCol(second, firstID), ckom.DerivedCol(second, firstTier)
			query := ckom.FromCTE(second).OrderBy(ckom.Asc(secondID)).Select2(secondID, secondTier)
			compiled, err := query.ToSQL()
			if err != nil || !strings.Contains(compiled.Statement, "WITH `__cte_1` AS (WITH `__cte_2` AS") ||
				!strings.Contains(compiled.Statement, "FROM `__cte_2`") ||
				!strings.Contains(compiled.Statement, "FROM `__cte_1`") {
				t.Fatalf("nested CTE statement = %q (error: %v)", compiled.Statement, err)
			}
			rows, err := query.All(t.Context(), client)
			if err != nil || len(rows) != 5 {
				t.Fatalf("nested CTE rows = %+v, want 5 rows (error: %v)", rows, err)
			}
			for i, row := range rows {
				if row.V1 != int32(i+1) {
					t.Errorf("row %d ID = %d, want %d", i, row.V1, i+1)
				}
			}
		})

		t.Run("count", func(t *testing.T) {
			ids := ckom.NewAnonymousCTE(baseUsers.Select(u.ID))
			count, err := ckom.FromCTE(ids).Where(ckom.Lte(ckom.DerivedCol(ids, u.ID), 100)).
				CountRows().One(t.Context(), client)
			if err != nil || count != 100 {
				t.Fatalf("CTE count = %d, want 100 (error: %v)", count, err)
			}
		})

		t.Run("left_join_coalesced", func(t *testing.T) {
			users := ckom.NewAnonymousCTE(baseUsers.Select(u.ID).Where(ckom.In(u.ID, []int32{1, 4999})))
			id := ckom.DerivedCol(users, u.ID)
			query, scope := ckom.FromCTE(users).With(users, oneUserEvents).
				LeftJoinScoped(oneUserEvents, ckom.EqExpr(id, ckom.DerivedCol(oneUserEvents, w.UserID)))
			events := ckom.JoinedNullable(scope, ckom.DerivedCol(oneUserEvents, eventCount))
			coalesced := fn.Coalesce[uint64](events, ckom.Literal(ckom.UInt64(), 0))
			rows, err := query.OrderBy(ckom.Asc(id)).Select2(id, ckom.As(coalesced, "events")).All(t.Context(), client)
			want := []ckom.Row2[int32, uint64]{{V1: 1, V2: 20}, {V1: 4999, V2: 0}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("coalesced rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("top_per_tier", func(t *testing.T) {
			tierSlice := ckom.NewAnonymousCTE(baseUsers.Select(u.ID, u.Tier).Where(ckom.Lte(u.ID, 20)))
			id, tier := ckom.DerivedCol(tierSlice, u.ID), ckom.DerivedCol(tierSlice, u.Tier)
			rows, err := ckom.FromCTE(tierSlice).OrderBy(ckom.Asc(tier), ckom.Asc(id)).LimitBy(2, tier).
				Select2(id, tier).All(t.Context(), client)
			if err != nil || len(rows) == 0 {
				t.Fatalf("expected top users per tier (error: %v)", err)
			}
			counts := make(map[string]int)
			for _, row := range rows {
				counts[row.V2]++
				if counts[row.V2] > 2 {
					t.Errorf("tier %q appears more than twice: %+v", row.V2, rows)
				}
			}
		})

		t.Run("stable_statement_and_pre_send_rejection", func(t *testing.T) {
			probe := &cteStartRecorder{}
			option := func(cfg *ckom.Config) {
				cfg.Plugins, cfg.UnsafeIncludeStatement = []ckom.QueryPlugin{probe}, true
			}
			observed := openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")), option)
			slice := ckom.NewAnonymousCTE(baseUsers.Select(u.ID).Where(ckom.Lte(u.ID, 3)))
			id := ckom.DerivedCol(slice, u.ID)
			query := ckom.FromCTE(slice).OrderBy(ckom.Asc(id)).Select1(id)
			first, err := query.All(t.Context(), observed)
			if err != nil {
				t.Fatal(err)
			}
			second, err := query.All(t.Context(), observed)
			if err != nil || !slices.Equal(first, second) || !slices.Equal(first, []int32{1, 2, 3}) {
				t.Fatalf("repeated CTE results = %v and %v, want [1 2 3] (error: %v)", first, second, err)
			}
			if s := probe.statements; len(s) != 2 || s[0] != s[1] || !strings.Contains(s[0], "`__cte_1`") {
				t.Fatalf("expected identical executed SQL with __cte_1, got %q", s)
			}

			on := ckom.EqExpr(u.ID, id)
			_, err = baseUsers.With(slice).LeftJoin(slice, on).LeftJoin(slice, on).
				Select1(u.ID).All(t.Context(), observed)
			chErr, ok := ckom.AsClickHouseError(err)
			if !ok || chErr.Kind != ckom.ErrorKindClientValidation || chErr.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(chErr.Message, `anonymous CTE "__cte_1" is reused in one SELECT`) {
				t.Errorf("expected anonymous CTE reuse validation before send, got %v", err)
			}
			if len(probe.statements) != 2 {
				t.Errorf("duplicate CTE started a query: %q", probe.statements)
			}
		})

		t.Run("server_error", func(t *testing.T) {
			ratio := ckom.As(ckom.TypedFuncExpr[int32]("intDiv", ckom.Int32().TypeInfo(),
				u.ID, ckom.Literal(ckom.Int32(), 0)), "ratio")
			bad := ckom.NewAnonymousCTE(baseUsers.Select(u.ID, ratio).Where(ckom.Eq(u.ID, 1)))
			_, err := ckom.FromCTE(bad).Select2(ckom.DerivedCol(bad, u.ID), ckom.DerivedCol(bad, ratio)).
				All(t.Context(), client)
			if !ckom.IsClickHouseError(err) {
				t.Fatalf("expected a ClickHouse error from intDiv, got %v", err)
			}
			chErr, _ := ckom.AsClickHouseError(err)
			if chErr.Kind != ckom.ErrorKindRequestFailed || chErr.ClickHouseName != "ILLEGAL_DIVISION" {
				t.Fatalf("expected ILLEGAL_DIVISION, got %+v", chErr)
			}
		})

		t.Run("where_group_having_order", func(t *testing.T) {
			id := ckom.DerivedCol(allEvents, w.UserID)
			bucket := cksql.Expr(cksql.Format("? % 3", id), ckom.Int32())
			count := fn.CountOf(id)
			rows, err := ckom.FromCTE(allEvents).Where(ckom.Lte(id, 30)).GroupBy(bucket).Having(ckom.Gt(count, 0)).
				OrderBy(ckom.Asc(bucket)).Select2(ckom.As(bucket, "bucket"), ckom.As(count, "ids")).All(t.Context(), client)
			want := []ckom.Row2[int32, uint64]{{V1: 0, V2: 10}, {V1: 1, V2: 10}, {V1: 2, V2: 10}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("bucket totals = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("dataset_baseline", func(t *testing.T) {
			for _, fixture := range []struct {
				table ckom.AnyTable
				want  int
			}{{u.Table, datasetCounts.Users}, {p.Table, datasetCounts.Pets}, {w.Table, datasetCounts.WebEvents}} {
				var count uint64
				query := cksql.Build("SELECT count() FROM ", fixture.table)
				if err := scanOne(t.Context(), client, query, &count); err != nil || count != uint64(fixture.want) {
					t.Errorf("fixture %v count = %d, want %d (error: %v)", fixture.table, count, fixture.want, err)
				}
			}
		})

		t.Run("nested_left_join_null", func(t *testing.T) {
			totals := ckom.AsSubquery(petQuery)
			inner, scope := baseUsers.LeftJoinScoped(totals, ckom.EqExpr(u.ID, ckom.DerivedCol(totals, p.OwnerID)))
			count := ckom.JoinedNullable(scope, ckom.DerivedCol(totals, petCount))
			derived := ckom.AsSubquery(inner.Select(u.ID, count))
			id, nullableCount := ckom.DerivedCol(derived, u.ID), ckom.DerivedCol(derived, count)
			rows, err := ckom.FromSubquery(derived).Where(ckom.Between(id, 4000, 4001)).OrderBy(ckom.Asc(id)).
				Select2(id, nullableCount).All(t.Context(), client)
			want := []ckom.Row2[int32, cktype.Option[uint64]]{
				{V1: 4000, V2: cktype.Some(uint64(2))}, {V1: 4001, V2: cktype.Null[uint64]()},
			}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("nested nullable rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("flat_default_projection", func(t *testing.T) {
			type userRow struct {
				ID        int32             `db:"id"`
				Name      string            `db:"name"`
				Tier      string            `db:"tier"`
				CreatedAt cktype.DateTime64 `db:"created_at"`
			}
			row, err := baseUsers.With(petTotals).LeftJoin(petTotals, ckom.EqExpr(u.ID, owner)).
				Where(ckom.Eq(u.ID, 1)).ScanStructs[userRow]().One(t.Context(), client)
			if err != nil || row.ID != 1 || row.Name != "alice" || row.Tier != "vip" {
				t.Fatalf("flat user row = %+v, want user 1 alice vip (error: %v)", row, err)
			}
		})

		_, err := ckom.RunInSession(t.Context(), client, func(_ context.Context, session *ckom.Session) (struct{}, error) {
			write := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
			t.Run("insert_select", func(t *testing.T) {
				builder := ckom.NewTableBuilder(uniqueTempName("cte_materialise"), ckom.NewMemory())
				id := addColumn(builder, "id", ckom.Int32())
				tier := addColumn(builder, "tier", ckom.String())
				target := builder.Build(ckom.TableOptions{})
				cteCreateTemporary(t, session, target)
				slice := ckom.NewAnonymousCTE(baseUsers.Select(u.ID, u.Tier).Where(ckom.In(u.ID, []int32{1, 2, 3})))
				source := ckom.FromCTE(slice).Select(ckom.DerivedCol(slice, u.ID), ckom.DerivedCol(slice, u.Tier))
				if err := ckom.InsertFromSelect(target, source, id, tier).Exec(t.Context(), session, write); err != nil {
					t.Fatal(err)
				}
				rows, err := ckom.From(target).OrderBy(ckom.Asc(id)).Select2(id, tier).All(t.Context(), session)
				want := []ckom.Row2[int32, string]{{V1: 1, V2: "vip"}, {V1: 2, V2: "trial"}, {V1: 3, V2: "trial"}}
				if err != nil || !slices.Equal(rows, want) {
					t.Fatalf("materialized CTE rows = %+v, want %+v (error: %v)", rows, want, err)
				}
			})

			t.Run("grouped_left_join_array_and_map", func(t *testing.T) {
				userBuilder := ckom.NewTableBuilder(uniqueTempName("cte_users"), ckom.NewMemory())
				id := addColumn(userBuilder, "id", ckom.Int32())
				name := addColumn(userBuilder, "name", ckom.String())
				users := userBuilder.Build(ckom.TableOptions{})
				cteCreateTemporary(t, session, users)

				profileBuilder := ckom.NewTableBuilder(uniqueTempName("cte_profiles"), ckom.NewMemory())
				userID := addColumn(profileBuilder, "user_id", ckom.Int32())
				tags := addColumn(profileBuilder, "tags", ckom.Array(ckom.String()))
				attrs := addColumn(profileBuilder, "attrs", ckom.Map(ckom.String(), ckom.String()))
				profiles := profileBuilder.Build(ckom.TableOptions{})
				cteCreateTemporary(t, session, profiles)

				if err := ckom.Insert(users).
					Values(ckom.Value(id, 1), ckom.Value(name, "matched")).
					Values(ckom.Value(id, 2), ckom.Value(name, "solo")).Exec(t.Context(), session, write); err != nil {
					t.Fatal(err)
				}
				entries := []cktype.MapEntry[string, string]{{Key: "k", Value: "v"}}
				if err := ckom.Insert(profiles).
					Values(ckom.Value(userID, 1), ckom.Value(tags, []string{"a"}), ckom.Value(attrs, entries)).
					Exec(t.Context(), session, write); err != nil {
					t.Fatal(err)
				}

				type profile struct {
					UserID int32
					Tags   []string
					Attrs  []cktype.MapEntry[string, string]
				}
				type groupedRow struct {
					ID      int32
					Name    string
					Profile *profile
				}
				query, scope := ckom.From(users).LeftJoinScoped(profiles, ckom.EqExpr(id, userID),
					ckom.WithMatchMarker("profile_matched"))
				type joinedRow struct {
					ID     int32
					Name   string
					Match  cktype.Option[uint8]
					UserID cktype.Option[int32]
					Tags   []string
					Attrs  []cktype.MapEntry[string, string]
				}
				rows, err := query.OrderBy(ckom.Asc(id)).SelectRow(func(b *ckom.RowBinder, row *joinedRow) {
					b.Bind(id, &row.ID)
					b.Bind(name, &row.Name)
					b.Bind(scope.MatchMarker(), &row.Match)
					b.Bind(ckom.JoinedNullable(scope, userID), &row.UserID)
					b.Bind(tags, &row.Tags)
					b.Bind(attrs, &row.Attrs)
				}).All(t.Context(), session)
				if err != nil {
					t.Fatal(err)
				}
				var grouped []groupedRow
				for _, row := range rows {
					value := groupedRow{ID: row.ID, Name: row.Name}
					switch {
					case row.Match == cktype.Some(uint8(1)):
						key, ok := row.UserID.Get()
						if !ok {
							t.Fatalf("matched profile missing user ID: %+v", row)
						}
						value.Profile = &profile{key, row.Tags, row.Attrs}
					case !row.Match.IsNull() || !row.UserID.IsNull() || len(row.Tags) != 0 || len(row.Attrs) != 0:
						t.Fatalf("unexpected values on unmatched profile: %+v", row)
					}
					grouped = append(grouped, value)
				}
				want := []groupedRow{{1, "matched", &profile{1, []string{"a"}, entries}}, {2, "solo", nil}}
				if !reflect.DeepEqual(grouped, want) {
					t.Fatalf("grouped profiles = %+v, want %+v (joined rows: %+v)", grouped, want, rows)
				}
			})
			return struct{}{}, nil
		}, ckom.WithSessionCleanupTimeout(15*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	})
}
