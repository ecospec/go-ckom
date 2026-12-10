package fn

import (
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
)

func TestCatalogCountsAndDefensiveClones(t *testing.T) {
	funcs := AllFunctions()
	if len(funcs) != 2033 {
		t.Fatalf("AllFunctions() len = %d, want 2033", len(funcs))
	}
	if !slices.IsSortedFunc(funcs, func(a, b FunctionInfo) int { return strings.Compare(a.Name, b.Name) }) {
		t.Fatal("AllFunctions() is not sorted by Name")
	}
	firstFuncName := funcs[0].Name
	funcs[0].Name = "MUTATED"
	if got := AllFunctions()[0].Name; got != firstFuncName {
		t.Fatalf("AllFunctions() mutated shared slice: got %q, want %q", got, firstFuncName)
	}

	tfs := AllTableFunctions()
	if len(tfs) != 99 {
		t.Fatalf("AllTableFunctions() len = %d, want 99", len(tfs))
	}
	firstTF := tfs[0].Name
	tfs[0].Name = "MUTATED"
	if got := AllTableFunctions()[0].Name; got != firstTF {
		t.Fatalf("AllTableFunctions() mutated shared slice: got %q, want %q", got, firstTF)
	}

	engs := AllEngines()
	if len(engs) != 85 {
		t.Fatalf("AllEngines() len = %d, want 85", len(engs))
	}
	firstEng := engs[0].Name
	engs[0].Name = "MUTATED"
	if got := AllEngines()[0].Name; got != firstEng {
		t.Fatalf("AllEngines() mutated shared slice: got %q, want %q", got, firstEng)
	}

	dts := AllDataTypes()
	if len(dts) != 141 {
		t.Fatalf("AllDataTypes() len = %d, want 141", len(dts))
	}
	firstDT := dts[0].Name
	dts[0].Name = "MUTATED"
	if got := AllDataTypes()[0].Name; got != firstDT {
		t.Fatalf("AllDataTypes() mutated shared slice: got %q, want %q", got, firstDT)
	}

	fmts := AllFormats()
	if len(fmts) != 117 {
		t.Fatalf("AllFormats() len = %d, want 117", len(fmts))
	}
	firstFmt := fmts[0].Name
	fmts[0].Name = "MUTATED"
	if got := AllFormats()[0].Name; got != firstFmt {
		t.Fatalf("AllFormats() mutated shared slice: got %q, want %q", got, firstFmt)
	}

	// Ensure FunctionSpec alias matches FunctionInfo.
	var spec FunctionSpec = funcs[1]
	if spec.Name != funcs[1].Name {
		t.Fatalf("FunctionSpec mismatch: %+v", spec)
	}
}

func TestCatalogLookups(t *testing.T) {
	// Exact matches and case-insensitive fallback ONLY when CaseInsensitive == true.
	if f, ok := Lookup("count"); !ok || f.Name != "count" || !f.IsAggregate || !f.CaseInsensitive {
		t.Fatalf("Lookup(count) = %+v, %v", f, ok)
	}
	if f, ok := Lookup("COUNT"); !ok || f.Name != "count" {
		t.Fatalf("Lookup(COUNT) = %+v, %v", f, ok)
	}
	if f, ok := Lookup("DATEDIFF"); !ok || f.Name != "dateDiff" {
		t.Fatalf("Lookup(DATEDIFF) = %+v, %v", f, ok)
	}
	if f, ok := Lookup("timeZone"); !ok || f.Name != "timeZone" || f.AliasTo != "timezone" {
		t.Fatalf("Lookup(timeZone) = %+v, %v", f, ok)
	}
	if f, ok := Lookup("TIMEZONE"); !ok || f.Name != "timezone" || f.AliasTo != "" {
		t.Fatalf("Lookup(TIMEZONE) = %+v, %v", f, ok)
	}

	// Case-sensitive functions must match exact spelling only.
	if f, ok := Lookup("AIClassify"); !ok || f.Name != "AIClassify" || f.AliasTo != "aiClassify" {
		t.Fatalf("Lookup(AIClassify) = %+v, %v", f, ok)
	}
	if f, ok := Lookup("aiClassify"); !ok || f.Name != "aiClassify" || f.AliasTo != "" {
		t.Fatalf("Lookup(aiClassify) = %+v, %v", f, ok)
	}
	if _, ok := Lookup("AICLASSIFY"); ok {
		t.Fatal("Lookup(AICLASSIFY) unexpectedly succeeded for case-sensitive function")
	}
	if _, ok := Lookup("CITYHASH64"); ok {
		t.Fatal("Lookup(CITYHASH64) unexpectedly succeeded for case-sensitive function")
	}
	if _, ok := Lookup("nonExistentFunctionXYZ"); ok {
		t.Fatal("Lookup(nonExistentFunctionXYZ) unexpectedly succeeded")
	}

	// Table functions.
	if tf, ok := LookupTableFunction("numbers"); !ok || tf.Name != "numbers" {
		t.Fatalf("LookupTableFunction(numbers) = %+v, %v", tf, ok)
	}
	if tf, ok := LookupTableFunction("arrowFlight"); !ok || tf.Name != "arrowFlight" {
		t.Fatalf("LookupTableFunction(arrowFlight) = %+v, %v", tf, ok)
	}
	if tf, ok := LookupTableFunction("arrowflight"); !ok || tf.Name != "arrowflight" {
		t.Fatalf("LookupTableFunction(arrowflight) = %+v, %v", tf, ok)
	}
	if _, ok := LookupTableFunction("NUMBERS"); ok {
		t.Fatal("LookupTableFunction(NUMBERS) unexpectedly succeeded")
	}

	// Table engines.
	if eng, ok := LookupEngine("MergeTree"); !ok || !eng.SupportsSettings || !eng.SupportsSortOrder || !eng.SupportsTTL {
		t.Fatalf("LookupEngine(MergeTree) = %+v, %v", eng, ok)
	}
	if eng, ok := LookupEngine("Memory"); !ok || !eng.SupportsSettings || eng.SupportsTTL {
		t.Fatalf("LookupEngine(Memory) = %+v, %v", eng, ok)
	}
	if _, ok := LookupEngine("mergetree"); ok {
		t.Fatal("LookupEngine(mergetree) unexpectedly succeeded")
	}

	// Data types.
	if dt, ok := LookupDataType("Int64"); !ok || dt.Name != "Int64" || dt.CaseInsensitive {
		t.Fatalf("LookupDataType(Int64) = %+v, %v", dt, ok)
	}
	if _, ok := LookupDataType("INT64"); ok {
		t.Fatal("LookupDataType(INT64) unexpectedly succeeded for case-sensitive type")
	}
	if dt, ok := LookupDataType("BOOL"); !ok || dt.Name != "Bool" || dt.AliasTo != "" {
		t.Fatalf("LookupDataType(BOOL) = %+v, %v", dt, ok)
	}
	if dt, ok := LookupDataType("bool"); !ok || dt.Name != "bool" || dt.AliasTo != "Bool" {
		t.Fatalf("LookupDataType(bool) = %+v, %v", dt, ok)
	}
	if dt, ok := LookupDataType("bigint"); !ok || dt.Name != "BIGINT" || dt.AliasTo != "Int64" {
		t.Fatalf("LookupDataType(bigint) = %+v, %v", dt, ok)
	}

	// Formats.
	if fmtInfo, ok := LookupFormat("JSONEachRow"); !ok || !fmtInfo.IsInput || !fmtInfo.IsOutput {
		t.Fatalf("LookupFormat(JSONEachRow) = %+v, %v", fmtInfo, ok)
	}
	if _, ok := LookupFormat("jsoneachrow"); ok {
		t.Fatal("LookupFormat(jsoneachrow) unexpectedly succeeded")
	}
}

func TestDynamicFunctionBuilders(t *testing.T) {
	x := raw("x", ckom.UInt64())
	checkExprs(t,
		expressionCase{ByName[uint64]("COUNT", x), "count(x)", ""},
		expressionCase{ByName[uint64]("cityHash64", x), "cityHash64(x)", ""},
		expressionCase{ByName[int64]("custom_udf", x), "custom_udf(x)", ""},
		expressionCase{Over(WindowByName[uint64]("ROW_NUMBER"), Window(OrderBy(ckom.Asc(x)))), "row_number() OVER (ORDER BY x ASC)", ""},
		expressionCase{ParametricByName[float64]("quantile", []any{0.95}, x), "quantile(0.95)(x)", ""},
		expressionCase{ParametricByName[float64]("quantile", []any{ckom.Literal(ckom.Float64(), 0.5)}, x), "quantile(0.5)(x)", ""},
	)
	invalid(t, ByName[int]("bad;name", x), "invalid function name")
	invalid(t, WindowByName[int]("bad;name", x), "invalid function name")
	invalid(t, ParametricByName[float64]("quantile", []any{nil}, x), "cannot be nil")
}
