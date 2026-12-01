package chtype

import (
	"slices"
	"testing"
)

func TestParseClickHouseJSONMetadata(t *testing.T) {
	const metadata = "JSON(max_dynamic_types=8, max_dynamic_paths=128, `nested.score` UInt32, user_id UInt64, SKIP `debug.trace`, SKIP REGEXP '^_tmp')"
	typ, err := Parse(metadata)
	if err != nil {
		t.Fatal(err)
	}
	const canonical = "JSON(max_dynamic_paths=128, max_dynamic_types=8, nested.score UInt32, user_id UInt64, SKIP debug.trace, SKIP REGEXP '^_tmp')"
	if typ.Format() != canonical || !typ.Equal(MustParse(canonical)) {
		t.Fatalf("type = %s, want %s", typ, canonical)
	}
	if hints := typ.JSONHints(); len(hints) != 2 || hints[0].Path != "nested.score" || hints[0].Type.Kind() != UInt32 {
		t.Fatalf("typed paths = %v", hints)
	}
	if skips := typ.JSONSkips(); !slices.Equal(skips, []string{"debug.trace"}) {
		t.Fatalf("skip paths = %v", skips)
	}
	const quoted = "JSON(`SKIP` UInt8, `path; with `` punctuation` UInt8, SKIP `REGEXP`)"
	if roundTrip := MustParse(quoted).Format(); roundTrip != quoted {
		t.Fatalf("quoted paths changed in round trip: %s", roundTrip)
	}
	if got := MustParse(`JSON("nested.score" UInt32)`).Format(); got != "JSON(nested.score UInt32)" {
		t.Fatalf("double-quoted path was not normalized: %s", got)
	}
	for _, invalid := range []string{
		"JSON(`nested.score UInt32)", "JSON(`nested.score` UInt32, nested.score UInt32)",
		"JSON(`max_dynamic_paths`=1)", "JSON(`` UInt8)", "JSON(`a\\0` UInt8)",
		"DateTime(\"UTC\")", "`UInt32`",
	} {
		if _, err := Parse(invalid); err == nil {
			t.Errorf("accepted invalid type %s", invalid)
		}
	}
}
