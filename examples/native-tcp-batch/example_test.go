package main

import (
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/query"
)

func TestNativeBatchSpecs(t *testing.T) {
	if err := readingRowPlan.Err(); err != nil {
		t.Fatalf("readingRowPlan: %v", err)
	}
	if err := totalsRowPlan.Err(); err != nil {
		t.Fatalf("totalsRowPlan: %v", err)
	}
	spec, err := query.InsertInto(readings).BatchSpec()
	if err != nil || !strings.HasSuffix(spec.Statement, "FORMAT Native") {
		t.Fatalf("BatchSpec = %q, err = %v", spec.Statement, err)
	}
	plan, err := readingQuery().ToSQL()
	if err != nil || !strings.Contains(plan.Statement, "FROM `ckom_example_native_readings`") {
		t.Fatalf("readingQuery = %q, err = %v", plan.Statement, err)
	}
}
