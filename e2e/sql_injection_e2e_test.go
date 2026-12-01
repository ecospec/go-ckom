//go:build e2e

package e2e_test

import (
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestSQLInjectionBoundEqualityAndTemplates(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()
		users := ckom.From(usersTable.Table)
		for _, tc := range []struct {
			name, value string
		}{
			{"quote", "alice'"},
			{"semicolon", "alice; SELECT 2"},
			{"union", "alice' UNION SELECT 'sentinel'"},
			{"line-comment", "alice' -- sentinel"},
			{"block-comment", "alice' /* sentinel */"},
			{"line-separator", "hello\u2028world"},
			{"paragraph-separator", "hello\u2029world"},
			{"positive-control", "alice"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var want uint64
				if tc.value == "alice" {
					want = 1
				}
				got, err := users.Where(ckom.Eq(usersTable.Name, tc.value)).CountRows().One(ctx, client)
				if err != nil || got != want {
					t.Fatalf("builder equality count = %d, want %d (error: %v)", got, want, err)
				}

				var formatted uint64
				query := cksql.Format("SELECT count() FROM ? WHERE ? = ?", usersTable.Table, usersTable.Name, tc.value)
				if err := scanOne(ctx, client, query, &formatted); err != nil || formatted != want {
					t.Fatalf("formatted equality count = %d, want %d (error: %v)", formatted, want, err)
				}

				var echoed string
				if err := scanOne(ctx, client, cksql.Format("SELECT ?", tc.value), &echoed); err != nil || echoed != tc.value {
					t.Fatalf("formatted parameter = %q, want %q (error: %v)", echoed, tc.value, err)
				}

				rows, err := client.QueryRaw(ctx, "SELECT {payload:String} AS payload",
					ckom.WithExecParams(map[string]any{"payload": tc.value}))
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				if !rows.Next() {
					t.Fatalf("raw parameter returned no row (error: %v)", rows.Err())
				}
				if err := rows.ScanRow(&echoed); err != nil || echoed != tc.value {
					t.Fatalf("raw parameter = %q, want %q (error: %v)", echoed, tc.value, err)
				}
				if rows.Next() || rows.Err() != nil {
					t.Fatalf("expected exactly one raw row (error: %v)", rows.Err())
				}
			})
		}
	})
}
