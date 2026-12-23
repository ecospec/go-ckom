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
		{0, "OK", true},
		{60, "UNKNOWN_TABLE", true},
		{159, "TIMEOUT_EXCEEDED", true},
		{1004, "STARTUP_SCRIPTS_ERROR", true},
		{-1, "", false},
		{999999, "", false},
	} {
		got, ok := errcodes.LookupClickHouseError(tc.code)
		if got != tc.want || ok != tc.ok {
			t.Errorf("LookupClickHouseError(%d) = (%q, %v), want (%q, %v)", tc.code, got, ok, tc.want, tc.ok)
		}
	}
	for _, tc := range []struct {
		status int
		want   bool
	}{{200, true}, {429, true}, {511, true}, {299, false}, {599, false}} {
		if got := errcodes.IsAssignedHTTPStatus(tc.status); got != tc.want {
			t.Errorf("IsAssignedHTTPStatus(%d) = %v, want %v", tc.status, got, tc.want)
		}
	}
}
