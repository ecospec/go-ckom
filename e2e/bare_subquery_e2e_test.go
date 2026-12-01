//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestBareSubquery(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u, p, w := usersTable, petsTable, webEventsTable

		t.Run("variable_bound", func(t *testing.T) {
			count := ckom.As(fn.CountOf(p.ID), "pet_count")
			counts := ckom.AsSubquery(ckom.From(p.Table).Select(p.OwnerID, count).GroupBy(p.OwnerID))
			owner, pets := ckom.DerivedCol(counts, p.OwnerID), ckom.DerivedCol(counts, count)
			rows, err := ckom.FromSubquery(counts).OrderBy(ckom.Desc(pets), ckom.Asc(owner)).Limit(3).
				Select2(owner, pets).All(t.Context(), client)
			want := []ckom.Row2[int32, uint64]{{V1: 1, V2: 2}, {V1: 2, V2: 2}, {V1: 3, V2: 2}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("top pet counts = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("inline_join", func(t *testing.T) {
			join := func(source ckom.Subquery) ckom.Query[ckom.MergeTree] {
				owner := ckom.DerivedColByName(source, "pet_owner", ckom.Int32())
				return ckom.From(u.Table).InnerJoin(source, ckom.EqExpr(u.ID, owner))
			}
			rows, err := join(ckom.AsSubquery(ckom.From(p.Table).
				Select(ckom.As(p.OwnerID, "pet_owner"), ckom.As(fn.CountOf(p.ID), "pet_count")).
				GroupBy(p.OwnerID))).OrderBy(ckom.Asc(u.ID)).Limit(3).
				Select2(u.ID, u.Name).All(t.Context(), client)
			want := []ckom.Row2[int32, string]{{V1: 1, V2: "alice"}, {V1: 2, V2: "bob"}, {V1: 3, V2: "charlie"}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("inline join rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("in_subquery", func(t *testing.T) {
			lowIDs := ckom.From(u.Table).Select(u.ID).Where(ckom.Lte(u.ID, 5))
			count, err := ckom.From(w.Table).Where(ckom.InSubquery(w.UserID, lowIDs)).
				Select1(fn.CountOf(w.EventID)).One(t.Context(), client)
			if err != nil || count != 100 {
				t.Fatalf("event count = %d, want 100 (error: %v)", count, err)
			}
		})

		t.Run("named_join", func(t *testing.T) {
			count := ckom.As(fn.CountOf(p.ID), "pc")
			owner := ckom.As(p.OwnerID, "owner")
			named := ckom.AsSubquery(ckom.From(p.Table).Select(owner, count).GroupBy(p.OwnerID)).As("pet_counts")
			query := ckom.From(u.Table).InnerJoin(named, ckom.EqExpr(u.ID, ckom.DerivedCol(named, owner)))
			query = query.OrderBy(ckom.Asc(u.ID)).Limit(3)
			projected := query.Select3(u.ID, u.Name, ckom.DerivedCol(named, count))
			compiled, err := projected.ToSQL()
			if err != nil || len(compiled.Metadata.Joins) != 1 || compiled.Metadata.Joins[0].SourceAlias != "pet_counts" {
				t.Fatalf("named join metadata = %+v (error: %v)", compiled.Metadata.Joins, err)
			}
			rows, err := projected.All(t.Context(), client)
			want := []ckom.Row3[int32, string, uint64]{
				{V1: 1, V2: "alice", V3: 2}, {V1: 2, V2: "bob", V3: 2}, {V1: 3, V2: "charlie", V3: 2},
			}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("named join rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		count := ckom.As(fn.CountOf(p.ID), "pet_count")
		countQuery := ckom.From(p.Table).Select(p.OwnerID, count).GroupBy(p.OwnerID)
		bare, cte := ckom.AsSubquery(countQuery), ckom.NewAnonymousCTE(countQuery)
		for _, tc := range []struct {
			name    string
			source  ckom.Relation
			ctes    []ckom.CTE
			aliased bool
		}{
			{name: "bare_left_join", source: bare},
			{name: "cte_left_join", source: cte, ctes: []ckom.CTE{cte}},
			{name: "aliased_left_join_projection", source: bare, aliased: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query, scope := ckom.From(u.Table).With(tc.ctes...).LeftJoinScoped(tc.source,
					ckom.EqExpr(u.ID, ckom.DerivedCol(tc.source, p.OwnerID)))
				projected := ckom.JoinedNullable(scope, ckom.DerivedCol(tc.source, count))
				want := []ckom.Row2[int32, cktype.Option[uint64]]{
					{V1: 3999, V2: cktype.Some(uint64(2))}, {V1: 4000, V2: cktype.Some(uint64(2))},
					{V1: 4001, V2: cktype.Null[uint64]()}, {V1: 4002, V2: cktype.Null[uint64]()},
				}
				low, high := int32(3999), int32(4002)
				if tc.aliased {
					projected = ckom.As(projected, "pets")
					low, high, want = 4000, 4001, want[1:3]
				}
				rows, err := query.Where(ckom.Between(u.ID, low, high)).OrderBy(ckom.Asc(u.ID)).
					Select2(u.ID, projected).All(t.Context(), client, ckom.WithExecSettings(ckom.Settings{"join_use_nulls": 1}))
				if err != nil || !slices.Equal(rows, want) {
					t.Fatalf("left join rows = %+v, want %+v (error: %v)", rows, want, err)
				}
			})
		}

		t.Run("computed_join_expressions", func(t *testing.T) {
			spentCol, countCol := ckom.As(u.ID, "spent"), ckom.As(u.ID, "cnt")
			oneUser := ckom.From(u.Table).Where(ckom.Eq(u.ID, 1))
			totals := ckom.AsSubquery(oneUser.Select(u.ID, spentCol))
			named := ckom.AsSubquery(oneUser.Select(u.ID, countCol), "totals")
			query, spentScope := ckom.From(u.Table).LeftJoinScoped(totals, ckom.EqExpr(u.ID, ckom.DerivedCol(totals, u.ID)))
			query, countScope := query.LeftJoinScoped(named, ckom.EqExpr(u.ID, ckom.DerivedCol(named, u.ID)))
			plus := ckom.JoinedNullable(spentScope, ckom.TypedFuncExpr[int64]("plus", ckom.Int64().TypeInfo(),
				ckom.DerivedCol(totals, spentCol), ckom.Literal(ckom.Int32(), 1)))
			text := ckom.JoinedNullable(countScope, ckom.TypedFuncExpr[string]("toString", ckom.String().TypeInfo(),
				ckom.DerivedCol(named, countCol)))
			rows, err := query.Where(ckom.In(u.ID, []int32{1, 5000})).OrderBy(ckom.Asc(u.ID)).
				Select3(u.ID, ckom.As(plus, "plus_spent"), ckom.As(text, "cnt_text")).All(t.Context(), client)
			want := []ckom.Row3[int32, cktype.Option[int64], cktype.Option[string]]{
				{V1: 1, V2: cktype.Some(int64(2)), V3: cktype.Some("1")},
				{V1: 5000, V2: cktype.Null[int64](), V3: cktype.Null[string]()},
			}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("computed join rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		_, err := ckom.RunInSession(t.Context(), client, func(_ context.Context, session *ckom.Session) (struct{}, error) {
			t.Run("computed_nullable_column", func(t *testing.T) {
				builder := ckom.NewTableBuilder(uniqueTempName("bare_nullable_plus"), ckom.NewMemory())
				id := addColumn(builder, "id", ckom.Int32())
				value := addColumn(builder, "nullable_int", ckom.Nullable(ckom.Int32()))
				metrics := builder.Build(ckom.TableOptions{})
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					if err := session.DropTable(ctx, metrics, ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
						t.Error(err)
					}
				})
				if err := session.CreateTemporaryTable(t.Context(), metrics); err != nil {
					t.Fatal(err)
				}
				write := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
				if err := ckom.Insert(metrics).
					Values(ckom.Value(id, 1), ckom.Value(value, cktype.Some(int32(2)))).
					Values(ckom.Value(id, 2), ckom.Value(value, cktype.Null[int32]())).
					Exec(t.Context(), session, write); err != nil {
					t.Fatal(err)
				}
				plus := ckom.TypedFuncExpr[cktype.Option[int64]]("plus", ckom.Nullable(ckom.Int64()).TypeInfo(),
					value, ckom.Literal(ckom.Int32(), 1))
				rows, err := ckom.From(metrics).OrderBy(ckom.Asc(id)).
					Select2(id, ckom.As(plus, "v")).All(t.Context(), session)
				want := []ckom.Row2[int32, cktype.Option[int64]]{
					{V1: 1, V2: cktype.Some(int64(3))}, {V1: 2, V2: cktype.Null[int64]()},
				}
				if err != nil || !slices.Equal(rows, want) {
					t.Fatalf("computed nullable rows = %+v, want %+v (error: %v)", rows, want, err)
				}
			})
			return struct{}{}, nil
		}, ckom.WithSessionCleanupTimeout(15*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	})
}
