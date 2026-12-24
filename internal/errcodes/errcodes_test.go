package errcodes_test

import (
	"testing"

	"github.com/ecospec/go-ckom/internal/errcodes"
)

func TestLookups(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
		ok   bool
	}{
		{0, "OK", true}, {60, "UNKNOWN_TABLE", true}, {159, "TIMEOUT_EXCEEDED", true},
		{1004, "STARTUP_SCRIPTS_ERROR", true}, {-1, "", false}, {999999, "", false},
	} {
		if got, ok := errcodes.LookupClickHouseError(tc.code); got != tc.want || ok != tc.ok {
			t.Errorf("LookupClickHouseError(%d) = (%q, %v), want (%q, %v)", tc.code, got, ok, tc.want, tc.ok)
		}
	}
}
