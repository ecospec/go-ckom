//go:build e2e

package e2e_test

import (
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestCatalogCoverageLiveClickHouse(t *testing.T) {
	requireE2E(t)
	client := newHTTPClient(t)
	ctx := t.Context()

	t.Run("system_functions", func(t *testing.T) {
		live, err := fetchSystemFunctions(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := fn.AllFunctions()
		if len(cat) != len(live) {
			t.Errorf("fn.AllFunctions() count = %d, live system.functions = %d", len(cat), len(live))
		}

		liveByName := make(map[string]systemFunctionInfo, len(live))
		for _, item := range live {
			liveByName[item.Name] = item
		}
		catByName := make(map[string]fn.FunctionInfo, len(cat))
		for _, item := range cat {
			catByName[item.Name] = item
		}

		for _, l := range live {
			c, ok := catByName[l.Name]
			if !ok {
				t.Errorf("missing function in fn.AllFunctions(): %q", l.Name)
				continue
			}
			if c.IsAggregate != (l.IsAggregate == 1) {
				t.Errorf("function %q IsAggregate = %t, live = %d", l.Name, c.IsAggregate, l.IsAggregate)
			}
			if c.CaseInsensitive != (l.CaseInsensitive == 1) {
				t.Errorf("function %q CaseInsensitive = %t, live = %d", l.Name, c.CaseInsensitive, l.CaseInsensitive)
			}
			if c.AliasTo != l.AliasTo {
				t.Errorf("function %q AliasTo = %q, live = %q", l.Name, c.AliasTo, l.AliasTo)
			}
			if c.Categories != l.Categories {
				t.Errorf("function %q Categories = %q, live = %q", l.Name, c.Categories, l.Categories)
			}
			looked, found := fn.Lookup(l.Name)
			if !found || looked.Name != l.Name {
				t.Errorf("fn.Lookup(%q) = (%+v, %t)", l.Name, looked, found)
			}
			if l.CaseInsensitive == 1 {
				if _, ok := fn.Lookup(strings.ToUpper(l.Name)); !ok {
					t.Errorf("fn.Lookup(UPPER(%q)) failed for case_insensitive=1", l.Name)
				}
				if _, ok := fn.Lookup(strings.ToLower(l.Name)); !ok {
					t.Errorf("fn.Lookup(lower(%q)) failed for case_insensitive=1", l.Name)
				}
			} else {
				upper := strings.ToUpper(l.Name)
				if _, existsExact := liveByName[upper]; !existsExact {
					// Ensure case-sensitive entries do not falsely match arbitrary uppercasing
					// unless another case-insensitive entry shares the lowercase key.
					ciCollision := false
					for _, cand := range live {
						if cand.CaseInsensitive == 1 && strings.EqualFold(cand.Name, l.Name) {
							ciCollision = true
							break
						}
					}
					if !ciCollision {
						if _, ok := fn.Lookup(upper); ok {
							t.Errorf("fn.Lookup(%q) unexpectedly matched case-sensitive %q", upper, l.Name)
						}
					}
				}
			}
		}
		for _, c := range cat {
			if _, ok := liveByName[c.Name]; !ok {
				t.Errorf("extra function in fn.AllFunctions() absent from live server: %q", c.Name)
			}
		}

		// Defensive clone invariant.
		if len(cat) > 0 {
			orig := cat[0].Name
			cat[0].Name = "__mutated__"
			if fn.AllFunctions()[0].Name != orig {
				t.Fatalf("fn.AllFunctions() did not return a defensive clone")
			}
		}
	})

	t.Run("system_keywords", func(t *testing.T) {
		live, err := fetchSystemKeywords(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := cksql.AllKeywords()
		if len(cat) != len(live) {
			t.Errorf("cksql.AllKeywords() count = %d, live system.keywords = %d", len(cat), len(live))
		}
		liveSet := make(map[string]struct{}, len(live))
		for _, kw := range live {
			liveSet[kw] = struct{}{}
		}
		catSet := make(map[string]struct{}, len(cat))
		for _, kw := range cat {
			catSet[kw] = struct{}{}
		}
		for _, kw := range live {
			if _, ok := catSet[kw]; !ok {
				t.Errorf("missing keyword in cksql.AllKeywords(): %q", kw)
				continue
			}
			if !cksql.IsKeyword(kw) || !cksql.IsKeyword(strings.ToLower(kw)) {
				t.Errorf("cksql.IsKeyword(%q) = false", kw)
			}
			if _, err := ckom.Select(cksql.Keyword(kw)).ToSQL(); err != nil {
				t.Errorf("cksql.Keyword(%q) compile error: %v", kw, err)
			}
		}
		for _, kw := range cat {
			if _, ok := liveSet[kw]; !ok {
				t.Errorf("extra keyword in cksql.AllKeywords() absent from live server: %q", kw)
			}
		}
		if cksql.IsKeyword("NOT_A_CLICKHOUSE_KEYWORD_XYZ") {
			t.Errorf("cksql.IsKeyword unexpectedly returned true for bogus keyword")
		}
		if len(cat) > 0 {
			orig := cat[0]
			cat[0] = "__MUTATED__"
			if cksql.AllKeywords()[0] != orig {
				t.Fatalf("cksql.AllKeywords() did not return a defensive clone")
			}
		}
	})

	t.Run("system_table_functions", func(t *testing.T) {
		live, err := fetchSystemTableFunctions(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := fn.AllTableFunctions()
		if len(cat) != len(live) {
			t.Errorf("fn.AllTableFunctions() count = %d, live = %d", len(cat), len(live))
		}
		liveSet := make(map[string]struct{}, len(live))
		for _, name := range live {
			liveSet[name] = struct{}{}
			if tf, ok := fn.LookupTableFunction(name); !ok || tf.Name != name {
				t.Errorf("fn.LookupTableFunction(%q) = (%+v, %t)", name, tf, ok)
			}
		}
		for _, tf := range cat {
			if _, ok := liveSet[tf.Name]; !ok {
				t.Errorf("extra table function in fn.AllTableFunctions(): %q", tf.Name)
			}
		}
		if len(cat) > 0 {
			orig := cat[0].Name
			cat[0].Name = "__mutated__"
			if fn.AllTableFunctions()[0].Name != orig {
				t.Fatalf("fn.AllTableFunctions() did not return a defensive clone")
			}
		}
	})

	t.Run("system_table_engines", func(t *testing.T) {
		live, err := fetchSystemTableEngines(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := fn.AllEngines()
		if len(cat) != len(live) {
			t.Errorf("fn.AllEngines() count = %d, live = %d", len(cat), len(live))
		}
		liveSet := make(map[string]struct{}, len(live))
		for _, name := range live {
			liveSet[name] = struct{}{}
			if eng, ok := fn.LookupEngine(name); !ok || eng.Name != name {
				t.Errorf("fn.LookupEngine(%q) = (%+v, %t)", name, eng, ok)
			}
		}
		for _, eng := range cat {
			if _, ok := liveSet[eng.Name]; !ok {
				t.Errorf("extra engine in fn.AllEngines(): %q", eng.Name)
			}
		}
		if len(cat) > 0 {
			orig := cat[0].Name
			cat[0].Name = "__mutated__"
			if fn.AllEngines()[0].Name != orig {
				t.Fatalf("fn.AllEngines() did not return a defensive clone")
			}
		}
	})

	t.Run("system_data_type_families", func(t *testing.T) {
		live, err := fetchSystemDataTypeFamilies(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := fn.AllDataTypes()
		if len(cat) != len(live) {
			t.Errorf("fn.AllDataTypes() count = %d, live = %d", len(cat), len(live))
		}
		liveByName := make(map[string]systemDataTypeInfo, len(live))
		for _, dt := range live {
			liveByName[dt.Name] = dt
			got, ok := fn.LookupDataType(dt.Name)
			if !ok || got.Name != dt.Name {
				t.Errorf("fn.LookupDataType(%q) = (%+v, %t)", dt.Name, got, ok)
				continue
			}
			if got.CaseInsensitive != (dt.CaseInsensitive == 1) || got.AliasTo != dt.AliasTo {
				t.Errorf("data type %q mismatch: got %+v, live %+v", dt.Name, got, dt)
			}
			if dt.CaseInsensitive == 1 {
				if _, ok := fn.LookupDataType(strings.ToUpper(dt.Name)); !ok {
					t.Errorf("fn.LookupDataType(UPPER(%q)) failed", dt.Name)
				}
			}
		}
		for _, dt := range cat {
			if _, ok := liveByName[dt.Name]; !ok {
				t.Errorf("extra data type in fn.AllDataTypes(): %q", dt.Name)
			}
		}
		if len(cat) > 0 {
			orig := cat[0].Name
			cat[0].Name = "__mutated__"
			if fn.AllDataTypes()[0].Name != orig {
				t.Fatalf("fn.AllDataTypes() did not return a defensive clone")
			}
		}
	})

	t.Run("system_formats", func(t *testing.T) {
		live, err := fetchSystemFormats(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		cat := fn.AllFormats()
		if len(cat) != len(live) {
			t.Errorf("fn.AllFormats() count = %d, live = %d", len(cat), len(live))
		}
		liveByName := make(map[string]systemFormatInfo, len(live))
		for _, fmtInfo := range live {
			liveByName[fmtInfo.Name] = fmtInfo
			got, ok := fn.LookupFormat(fmtInfo.Name)
			if !ok || got.Name != fmtInfo.Name {
				t.Errorf("fn.LookupFormat(%q) = (%+v, %t)", fmtInfo.Name, got, ok)
				continue
			}
			if got.IsInput != (fmtInfo.IsInput == 1) || got.IsOutput != (fmtInfo.IsOutput == 1) {
				t.Errorf("format %q mismatch: got %+v, live %+v", fmtInfo.Name, got, fmtInfo)
			}
		}
		for _, fmtInfo := range cat {
			if _, ok := liveByName[fmtInfo.Name]; !ok {
				t.Errorf("extra format in fn.AllFormats(): %q", fmtInfo.Name)
			}
		}
		if len(cat) > 0 {
			orig := cat[0].Name
			cat[0].Name = "__mutated__"
			if fn.AllFormats()[0].Name != orig {
				t.Fatalf("fn.AllFormats() did not return a defensive clone")
			}
		}
	})
}
