package main

import (
	"strings"
	"testing"
)

func TestDecimalSumQuery(t *testing.T) {
	q, rp := totalsQuery()
	if err := rp.Err(); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	plan, err := q.ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	for _, want := range []string{"SELECT", "CAST(sum(`probes`.`signal`) AS Decimal(38, 5))", "WHERE `probes`.`status` = {ckp_1:Int16}", "GROUP BY `probes`.`probe_id`", "LIMIT 20"} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("SQL missing %q:\n%s", want, plan.Statement)
		}
	}
}
