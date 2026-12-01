//go:build e2e

package e2e_test

import (
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestInjectionRawSQLStatementBoundaries(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()
		for _, sql := range []string{
			"SELECT 1; SELECT 2",
			"SELECT 1; /* separator */ SELECT 2",
			"SELECT 1; -- separator\nSELECT 2",
		} {
			rows, err := client.QueryRaw(ctx, sql)
			if rows != nil {
				rows.Close()
			}
			for _, result := range []struct {
				entry string
				err   error
			}{
				{"QueryRaw", err},
				{"Exec", client.Exec(ctx, sql)},
			} {
				got, ok := ckom.AsClickHouseError(result.err)
				if !ok || got.Kind != ckom.ErrorKindClientValidation || got.ExecutionState != ckom.ExecutionStateNotSent ||
					!strings.Contains(got.Error(), "multiple statements") {
					t.Errorf("%s(%q) error = %v, want pre-send multiple-statement validation", result.entry, sql, result.err)
				}
			}
		}

		for _, tc := range []struct{ sql, want string }{
			{"SELECT 'one; two' AS value;", "one; two"},
			{"SELECT 'block' /* ; SELECT 2 */ AS value;", "block"},
			{"SELECT 'line' -- ; SELECT 2\nAS value;", "line"},
		} {
			var got string
			if err := scanOne(ctx, client, cksql.Raw(tc.sql), &got); err != nil || got != tc.want {
				t.Errorf("%q returned %q, want %q (error: %v)", tc.sql, got, tc.want, err)
			}
			if err := client.Exec(ctx, tc.sql); err != nil {
				t.Errorf("Exec(%q): %v", tc.sql, err)
			}
		}
	})
}
