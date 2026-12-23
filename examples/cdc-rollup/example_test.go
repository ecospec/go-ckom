package main

import (
	"strings"
	"testing"
)

func TestCDCRollupSQL(t *testing.T) {
	rollupCurrent, rollupDaily, readQ := rollupQueries()
	p1, err := rollupCurrent.ToSQL()
	if err != nil {
		t.Fatalf("rollupCurrent: %v", err)
	}
	if !strings.Contains(p1.Statement, "FROM `orders_cdc` FINAL") {
		t.Fatalf("expected FINAL in rollupCurrent:\n%s", p1.Statement)
	}
	p2, err := rollupDaily.ToSQL()
	if err != nil {
		t.Fatalf("rollupDaily: %v", err)
	}
	if !strings.Contains(p2.Statement, "INSERT INTO `daily_revenue`") {
		t.Fatalf("unexpected rollupDaily:\n%s", p2.Statement)
	}
	if _, err := readQ.ToSQL(); err != nil {
		t.Fatalf("readQ: %v", err)
	}
}
