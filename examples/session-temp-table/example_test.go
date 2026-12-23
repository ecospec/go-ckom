package main

import (
	"strings"
	"testing"
)

func TestSessionTempTableQuery(t *testing.T) {
	plan, err := joinedQuery().ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	for _, want := range []string{"WITH `staged_orders` AS", "LEFT JOIN `ckom_example_session_adjustments`", "INNER JOIN `ckom_example_session_products`"} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("SQL missing %q:\n%s", want, plan.Statement)
		}
	}
}
