package main

import (
	"strings"
	"testing"
)

func TestLeftJoinQuery(t *testing.T) {
	q, rp := missionsQuery()
	if err := rp.Err(); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	plan, err := q.ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	for _, want := range []string{"LEFT JOIN `missions`", "IS NOT NULL", "ORDER BY `probes`.`probe_id` ASC"} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("SQL missing %q:\n%s", want, plan.Statement)
		}
	}
	if plan.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatalf("expected forced join_use_nulls=1, got %v", plan.ForcedSettings)
	}
}
