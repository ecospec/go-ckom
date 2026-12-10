package fn

import (
	"reflect"
	"testing"

	"github.com/MunMunMiao/go-ckom"
)

func TestChallengerFnClickHouseParityRegressions(t *testing.T) {
	t.Run("ViewTable_single_parens", func(t *testing.T) {
		out, err := ckom.FromTableFn(ViewTable(ckom.Select(ckom.LiteralAny(1)))).Select(ckom.LiteralAny(1)).ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		// ClickHouse view(SELECT ...) rejects double parentheses view((SELECT ...)) with Code 62 SYNTAX_ERROR.
		if want := "SELECT 1 FROM view(SELECT 1)"; out.Statement != want {
			t.Errorf("ViewTable SQL = %q, want %q", out.Statement, want)
		}
	})

	t.Run("Locate_needle_before_haystack", func(t *testing.T) {
		haystack := raw("haystack", ckom.String())
		needle := raw("needle", ckom.String())
		out, err := ckom.Select(Locate(haystack, needle)).ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		// ClickHouse locate(needle, haystack[, pos]) reverses position(haystack, needle[, pos]).
		if want := "SELECT locate(needle, haystack)"; out.Statement != want {
			t.Errorf("Locate SQL = %q, want %q", out.Statement, want)
		}
	})

	t.Run("UTMToGeo_four_arguments", func(t *testing.T) {
		// ClickHouse UTMToGeo(easting, northing, zone, is_north) requires 4 arguments, not 1.
		if got := reflect.TypeOf(UTMToGeo).NumIn(); got != 4 {
			t.Errorf("UTMToGeo param count = %d, want 4", got)
		}
	})

	t.Run("JSONArrayLength_single_argument", func(t *testing.T) {
		// ClickHouse JSONArrayLength(json) accepts 1 argument only (no path arguments).
		fnType := reflect.TypeOf(JSONArrayLength)
		if fnType.IsVariadic() || fnType.NumIn() != 1 {
			t.Errorf("JSONArrayLength signature = %s (variadic=%t, numIn=%d), want 1 non-variadic argument", fnType, fnType.IsVariadic(), fnType.NumIn())
		}
	})

	t.Run("ApproxTop_three_tuple_result", func(t *testing.T) {
		// ClickHouse approx_top_k and approx_top_sum return Array(Tuple(item, count, error)) (3-tuples), not Pair (2-tuples).
		wantElem := reflect.TypeFor[ckom.Triple[string, uint64, uint64]]()
		if got := reflect.TypeOf(ApproxTopK[string]).Out(0); got != reflect.TypeFor[ckom.WindowExpr[[]ckom.Triple[string, uint64, uint64]]]() {
			t.Errorf("ApproxTopK return = %s (elem %s), want WindowExpr[[]%s]", got, got, wantElem)
		}
		if got := reflect.TypeOf(ApproxTopSum[string]).Out(0); got != reflect.TypeFor[ckom.WindowExpr[[]ckom.Triple[string, uint64, uint64]]]() {
			t.Errorf("ApproxTopSum return = %s, want WindowExpr[[]%s]", got, wantElem)
		}
	})
}
