package cksql

import (
	"slices"
	"strings"
	"testing"
)

func TestAllKeywordsAndImmutability(t *testing.T) {
	kws := AllKeywords()
	if len(kws) != 671 {
		t.Fatalf("AllKeywords() len = %d, want 671", len(kws))
	}
	if !slices.IsSorted(kws) {
		t.Fatal("AllKeywords() is not sorted")
	}
	seen := make(map[string]struct{}, len(kws))
	for _, kw := range kws {
		if kw == "" {
			t.Fatal("AllKeywords() contains empty keyword")
		}
		if _, dup := seen[kw]; dup {
			t.Fatalf("AllKeywords() contains duplicate %q", kw)
		}
		seen[kw] = struct{}{}
		if !IsKeyword(kw) || !IsKeyword(strings.ToLower(kw)) || !IsKeyword(strings.ToUpper(kw)) {
			t.Fatalf("IsKeyword(%q) failed case-insensitive check", kw)
		}
	}

	first := kws[0]
	kws[0] = "MUTATED_KEYWORD"
	if got := AllKeywords()[0]; got != first {
		t.Fatalf("AllKeywords() mutated shared slice: got %q, want %q", got, first)
	}
	if IsKeyword("MUTATED_KEYWORD") {
		t.Fatal("mutating AllKeywords() affected IsKeyword")
	}
}

func TestIsKeywordCases(t *testing.T) {
	for _, wantTrue := range []string{
		"SELECT", "select", "Select",
		"ADD COLUMN", "add column",
		"WITH TIES", "with ties",
		"GROUPING SETS", "grouping sets",
		"Protobuf", "protobuf", "PROTOBUF",
		"Files", "files",
		"bagexpansion", "base_backup", "cluster_host_ids",
	} {
		if !IsKeyword(wantTrue) {
			t.Errorf("IsKeyword(%q) = false, want true", wantTrue)
		}
	}
	for _, wantFalse := range []string{
		"", " ", "SELECT ", " SELECT", "not_a_keyword", "SELECT 1", "DROP TABLE; --",
	} {
		if IsKeyword(wantFalse) {
			t.Errorf("IsKeyword(%q) = true, want false", wantFalse)
		}
	}
}
