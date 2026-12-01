//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"testing"

	"github.com/MunMunMiao/go-ckom"
)

func TestInjectionValuesMembershipAndPatterns(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()
		users := ckom.From(usersTable.Table)
		for _, value := range []string{"alice'", "alice; SELECT 2", "alice' UNION SELECT 'sentinel'", "alice' -- sentinel", "hello\u2028world", "hello\u2029world"} {
			values := []string{value, "alice"}
			for _, tc := range []struct {
				name string
				pred ckom.BoolExpr
				want uint64
			}{
				{"IN", ckom.In(usersTable.Name, values), 1},
				{"NOT IN", ckom.NotIn(usersTable.Name, values), uint64(datasetCounts.Users - 1)},
				{"LIKE", ckom.Like(usersTable.Name, value), 0},
				{"ILIKE", ckom.ILike(usersTable.Name, value), 0},
				{"NOT LIKE", ckom.NotLike(usersTable.Name, value), uint64(datasetCounts.Users)},
				{"NOT ILIKE", ckom.NotILike(usersTable.Name, value), uint64(datasetCounts.Users)},
				{"contains", ckom.Contains(usersTable.Name, value), 0},
				{"starts with", ckom.StartsWith(usersTable.Name, value), 0},
				{"ends with", ckom.EndsWith(usersTable.Name, value), 0},
			} {
				got, err := users.Where(tc.pred).CountRows().One(ctx, client)
				if err != nil || got != tc.want {
					t.Errorf("%s %q count = %d, want %d (error: %v)", tc.name, value, got, tc.want, err)
				}
			}
			got, err := users.Where(ckom.In(usersTable.Name, values)).Select1(usersTable.ID).One(ctx, client)
			if err != nil || got != 1 {
				t.Errorf("IN %q matched user ID %d, want 1 (error: %v)", value, got, err)
			}
		}
	})
}

func TestInjectionValuesLiteralPatternHelpers(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		builder := ckom.NewTableBuilder(uniqueTempName("injv_patterns"), ckom.NewMemory())
		id := addColumn(builder, "id", ckom.Int32())
		name := addColumn(builder, "name", ckom.String())
		table := builder.Build(ckom.TableOptions{Temporary: true})

		_, err := ckom.RunInSession(t.Context(), client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
			if err := session.CreateTemporaryTable(ctx, table); err != nil {
				return struct{}{}, err
			}
			var rows [][]ckom.Assignment
			for i, value := range []string{
				"Needle%_\\tail", "preNeedle%_\\tail", "Needle%_\\tailpost", "NEEDLE%_\\TAIL",
				"NeedleX_\\tail", "Needle%X\\tail", "Needle%_tail",
				"price100%real", "price100Xreal", "tag_user_1", "tag_userA1",
			} {
				rows = append(rows, []ckom.Assignment{ckom.Value(id, int32(i+1)), ckom.Value(name, value)})
			}
			if err := ckom.Insert(table).ValuesRows(rows...).Exec(ctx, session, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				return struct{}{}, err
			}

			const literal = "Needle%_\\tail"
			for _, tc := range []struct {
				name string
				pred ckom.BoolExpr
				want []int32
			}{
				{"LIKE percent control", ckom.Like(name, "price100%real"), []int32{8, 9}},
				{"LIKE underscore control", ckom.Like(name, "tag_user_1"), []int32{10, 11}},
				{"ILIKE case control", ckom.ILike(name, "PRICE100%REAL"), []int32{8, 9}},
				{"contains", ckom.Contains(name, literal), []int32{1, 2, 3}},
				{"starts with", ckom.StartsWith(name, literal), []int32{1, 3}},
				{"ends with", ckom.EndsWith(name, literal), []int32{1, 2}},
				{"contains ignoring case", ckom.ContainsIgnoreCase(name, literal), []int32{1, 2, 3, 4}},
				{"starts with ignoring case", ckom.StartsWithIgnoreCase(name, literal), []int32{1, 3, 4}},
				{"ends with ignoring case", ckom.EndsWithIgnoreCase(name, literal), []int32{1, 2, 4}},
			} {
				got, err := ckom.From(table).Where(tc.pred).OrderBy(ckom.Asc(id)).Select1(id).All(ctx, session)
				if err != nil || !slices.Equal(got, tc.want) {
					t.Errorf("%s matched IDs %v, want %v (error: %v)", tc.name, got, tc.want, err)
				}
			}
			return struct{}{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
