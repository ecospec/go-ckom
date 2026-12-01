//go:build e2e

package e2e_test

import (
	"maps"
	"regexp"
	"slices"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestBuilderAnalytics(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		u, w, r := usersTable, webEventsTable, rewardEventsTable
		events := ckom.From(w.Table)
		rewards := ckom.From(r.Table)
		sum := fn.SumDecimal(w.Revenue)

		t.Run("CTE and aliased subquery", func(t *testing.T) {
			month := ckom.As(fn.ToStartOfMonth(w.ViewedAt), "month")
			total := ckom.As(sum, "total_revenue")
			monthly := ckom.NewCTE("monthly", events.Where(ckom.Lt(w.UserID, 6)).
				GroupBy(fn.ToStartOfMonth(w.ViewedAt), w.UserID).Select(month, w.UserID, total))
			monthlyUser := ckom.DerivedCol(monthly, w.UserID)
			monthlyRevenue := ckom.DerivedCol(monthly, total)

			top := ckom.AsSubquery(ckom.FromCTE(monthly).
				Select(ckom.DerivedCol(monthly, month), monthlyUser, monthlyRevenue).
				OrderBy(ckom.Asc(monthlyUser)).Limit(5), "top_users")
			topUser := ckom.DerivedCol(top, monthlyUser)
			got, err := ckom.FromSubquery(top).
				InnerJoin(u.Table, ckom.EqExpr(u.ID, topUser)).OrderBy(ckom.Asc(topUser)).
				Select3(topUser, u.Name, ckom.DerivedCol(top, monthlyRevenue)).All(t.Context(), client)
			if err != nil || len(got) != 5 {
				t.Fatalf("top users count = %d, want 5 (error: %v)", len(got), err)
			}
			if got[0].V1 != 1 || got[0].V2 != "alice" {
				t.Fatalf("first top user = (%d, %q), want (1, alice)", got[0].V1, got[0].V2)
			}
		})

		t.Run("grouping, having, offset and limit by", func(t *testing.T) {
			ctx := t.Context()
			positiveSum := fn.Call[bool]("greater", sum, ckom.Literal(ckom.Int32(), 0))
			grouped, err := events.GroupBy(w.Country, w.DeviceType).Having(positiveSum).
				OrderBy(ckom.Asc(w.Country), ckom.Asc(w.DeviceType)).Limit(6).Offset(2).
				Select3(w.Country, w.DeviceType, ckom.As(sum, "total_revenue")).All(ctx, client)
			if err != nil || len(grouped) != 6 {
				t.Fatalf("grouped rows count = %d, want 6 (error: %v)", len(grouped), err)
			}
			first := grouped[0]
			if matches, _ := regexp.MatchString(`^\d+\.\d+$`, first.V3.String()); first.V1 == "" || first.V2 == "" || !matches {
				t.Fatalf("first group = (%q, %q, %s), want country, device and positive decimal text", first.V1, first.V2, first.V3.String())
			}

			top, err := events.OrderBy(ckom.Asc(w.Country), ckom.Desc(w.Revenue), ckom.Asc(w.UserID)).
				LimitBy(2, w.Country).Select3(w.Country, w.UserID, w.Revenue).All(ctx, client)
			if err != nil || len(top) != 8 {
				t.Fatalf("country top rows count = %d, want 8 (error: %v)", len(top), err)
			}
			buckets := make(map[string]int)
			for _, row := range top {
				buckets[row.V1]++
			}
			if !slices.Equal(slices.Sorted(maps.Values(buckets)), []int{2, 2, 2, 2}) {
				t.Fatalf("country buckets = %v, want four countries with two rows each", buckets)
			}
		})

		t.Run("joins and predicates over FINAL scopes", func(t *testing.T) {
			ctx := t.Context()
			finalRewards := ckom.Final(rewards).Where(ckom.Eq(r.IsDeleted, 0)).Select(r.UserID)
			rewardScope := ckom.AsSubquery(finalRewards.Limit(10), "reward_scope")
			rewardUser := ckom.DerivedCol(rewardScope, r.UserID)
			owner := u.Table.As("owner")
			ownerID, ownerName := ckom.ColFrom(owner, u.ID), ckom.ColFrom(owner, u.Name)
			owners := ckom.From(owner)
			eventUsers := ckom.AsSubquery(events.Where(ckom.Lte(w.UserID, 5)).
				OrderBy(ckom.Asc(w.EventID)).Limit(5).Select(w.UserID), "scoped_event_users")
			inner, err := owners.InnerJoin(w.Table, ckom.EqExpr(ownerID, w.UserID)).
				Where(ckom.And(ckom.InSubquery(ownerID, eventUsers),
					ckom.Exists(ckom.FromSubquery(rewardScope).Select(rewardUser).Limit(1)))).
				OrderBy(ckom.Asc(ownerID), ckom.Asc(w.EventID)).Limit(5).
				Select3(ownerID, ownerName, w.DeviceType).All(ctx, client)
			if err != nil || len(inner) != 5 {
				t.Fatalf("inner join count = %d, want 5 (error: %v)", len(inner), err)
			}
			if want := (ckom.Row3[int32, string, string]{V1: 1, V2: "alice", V3: "ios"}); inner[0] != want {
				t.Fatalf("first inner join row = %+v, want %+v", inner[0], want)
			}

			finalScope := ckom.AsSubquery(finalRewards, "final_reward_scope")
			finalUser := ckom.DerivedCol(finalScope, r.UserID)
			left, joined := owners.LeftJoinScoped(finalScope, ckom.EqExpr(ownerName, finalUser))
			got, err := left.Where(ckom.Eq(ownerID, 4001)).Limit(1).
				Select2(ownerID, ckom.JoinedNullable(joined, finalUser)).One(ctx, client)
			want := ckom.Row2[int32, cktype.Option[string]]{V1: 4001, V2: cktype.Some("user_4001")}
			if err != nil || got != want {
				t.Fatalf("left join row = %+v, want %+v (error: %v)", got, want, err)
			}
		})

		t.Run("unaliased FINAL and left join nulls", func(t *testing.T) {
			query, joined := rewards.LeftJoinScoped(u.Table, ckom.EqExpr(r.UserID, u.Name))
			got, err := ckom.Final(query.Where(
				ckom.In(r.UserID, []string{"user_1", "user_4001"}), ckom.Eq(r.IsDeleted, 0))).
				OrderBy(ckom.Asc(r.UserID), ckom.Asc(r.ID)).LimitBy(1, r.UserID).Limit(2).
				Select3(r.UserID, r.ID, ckom.JoinedNullable(joined, u.Name)).All(t.Context(), client)
			want := []ckom.Row3[string, int32, cktype.Option[string]]{
				{V1: "user_1", V2: 1, V3: cktype.Null[string]()},
				{V1: "user_4001", V2: 4001, V3: cktype.Some("user_4001")},
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("FINAL left join rows = %+v, want %+v (error: %v)", got, want, err)
			}
		})

		t.Run("aliased FINAL with a CTE and correlated predicate", func(t *testing.T) {
			allowed := ckom.NewCTE("allowed_users", ckom.From(u.Table).
				Where(ckom.In(u.ID, []int32{4001, 4002})).Select(ckom.As(u.Name, "user_name")))
			allowedName := ckom.DerivedColByName(allowed, "user_name", ckom.String())
			log := r.Table.As("reward_events_cte_final")
			userID, id := ckom.ColFrom(log, r.UserID), ckom.ColFrom(log, r.ID)
			deleted := ckom.ColFrom(log, r.IsDeleted)
			match := ckom.FromCTE(allowed).Select(allowedName).Where(ckom.EqExpr(allowedName, userID)).Limit(1)
			query := ckom.From(log).With(allowed).
				InnerJoin(allowed, ckom.EqExpr(userID, allowedName)).
				Where(ckom.Eq(deleted, 0), ckom.Exists(match))
			got, err := ckom.Final(query).
				OrderBy(ckom.Asc(userID), ckom.Asc(id)).LimitBy(1, userID).Limit(2).
				Select2(userID, id).All(t.Context(), client)
			want := []ckom.Row2[string, int32]{{V1: "user_4001", V2: 4001}, {V1: "user_4002", V2: 4002}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("FINAL CTE rows = %+v, want %+v (error: %v)", got, want, err)
			}
		})

		t.Run("Decimal precision", func(t *testing.T) {
			ctx := t.Context()
			decimalText := regexp.MustCompile(`^-?\d+(?:\.\d+)?$`)
			explicit := ckom.TypedFuncExpr[cktype.Decimal]("toDecimal128", ckom.Decimal(38, 2).TypeInfo(),
				sum, ckom.Literal(ckom.UInt8(), 2))
			raw := ckom.Cast(ckom.RawExpr[cktype.Decimal](cksql.Format("sum(?)", w.Revenue)), ckom.Decimal(18, 2))
			aggregates, err := events.GroupBy(w.Country).OrderBy(ckom.Asc(w.Country)).Limit(2).
				Select4(w.Country, ckom.As(sum, "auto_sum"), ckom.As(explicit, "to_decimal"), ckom.As(raw, "raw_cast")).
				All(ctx, client)
			if err != nil || len(aggregates) == 0 {
				t.Fatalf("Decimal aggregate count = %d, want at least one row (error: %v)", len(aggregates), err)
			}
			for _, row := range aggregates {
				for _, value := range []cktype.Decimal{row.V2, row.V3, row.V4} {
					if !decimalText.MatchString(value.String()) || value.Scale() != 2 {
						t.Errorf("%s aggregate = %s with scale %d, want decimal text at scale 2", row.V1, value.String(), value.Scale())
					}
				}
				if row.V2.String() != row.V4.String() {
					t.Errorf("%s aggregate sum = %s, raw cast = %s", row.V1, row.V2.String(), row.V4.String())
				}
			}

			widened, err := events.OrderBy(ckom.Asc(w.EventID)).Limit(3).
				Select2(w.EventID, ckom.As(ckom.Cast(w.Revenue, ckom.Decimal(20, 5)), "widened")).All(ctx, client)
			want := []string{"0.00000", "0.10000", "0.20000"}
			if err != nil || len(widened) != len(want) {
				t.Fatalf("widened Decimal rows = %d, want %d (error: %v)", len(widened), len(want), err)
			}
			for i, row := range widened {
				if row.V1 != uint64(i+1) || row.V2.Scale() != 5 || row.V2.String() != want[i] {
					t.Errorf("widened Decimal row = (%d, %s, scale %d), want (%d, %s, scale 5)",
						row.V1, row.V2.String(), row.V2.Scale(), i+1, want[i])
				}
			}

			minMax, err := rewards.GroupBy(r.UserID).OrderBy(ckom.Asc(r.UserID)).Limit(1).
				Select3(r.UserID, ckom.As(fn.Min(r.RewardPoints), "min_reward_points"),
					ckom.As(fn.Max(r.RewardPoints), "max_reward_points")).One(ctx, client)
			if err != nil || minMax.V2.Scale() != 5 || minMax.V3.Scale() != 5 ||
				!decimalText.MatchString(minMax.V2.String()) || !decimalText.MatchString(minMax.V3.String()) {
				t.Fatalf("reward min/max = (%s, %s), want scale-5 Decimal values (error: %v)",
					minMax.V2.String(), minMax.V3.String(), err)
			}
		})
	})
}
