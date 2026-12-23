package query_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestCompileFailProofs compiles 33 negative Go programs against this module
// via `go build` to prove every static safety invariant fails at compile time.
func TestCompileFailProofs(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	modRoot := filepath.Dir(cwd)

	const header = `package negtest

import (
	"embed"
	"io/fs"
	"os"

	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

var (
	_ = embed.FS{}
	_ fs.FS
	_ = os.DirFS
	_ = cktype.Second
	_ = expr.Count
	_ = query.From[schema.CapPlain]
	_ = cksql.SQL
)

type PlainMT struct {
	schema.Table[PlainMT, schema.CapMergeTree]
	ID       schema.Col[string]
	Status   schema.Col[int16]
	Amount   schema.Col[cktype.Decimal]
	Flag     schema.Col[bool]
	Computed schema.ComputedCol[string]
	Secret   schema.EphemeralCol[string]
}

type MemTbl struct {
	schema.Table[MemTbl, schema.CapPlain]
	ID schema.Col[string]
}

var mtTbl = schema.Define("mt", func(t *PlainMT, d *schema.Def[schema.CapMergeTree]) {
	t.ID, t.Status = d.Col("id", schema.String()), d.Col("status", schema.Int16())
	t.Amount, t.Flag = d.Col("amount", schema.Decimal128(18)), d.Col("flag", schema.Bool())
	t.Computed = d.Materialized("comp", schema.String(), expr.Upper(t.ID))
	t.Secret = d.Ephemeral("secret", schema.String())
	d.Engine(schema.MergeTree())
})
var distMTTbl = schema.Define("dist_mt", func(t *PlainMT, d *schema.Def[schema.CapMergeTree]) {
	t.ID = d.Col("id", schema.String())
	d.Engine(schema.Distributed(schema.MergeTree(), schema.DistConfig{Cluster: "c", Table: "mt"}))
})
var memTbl = schema.Define("mem", func(t *MemTbl, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.String())
	d.Engine(schema.Memory())
})
`
	cases := []struct{ name, body string }{
		{"01_Final_on_MergeTree", `func f() { _ = query.From(mtTbl).Pipe(query.Final) }`},
		{"02_Final_on_Distributed_MergeTree", `func f() { _ = query.From(distMTTbl).Pipe(query.Final) }`},
		{"03_Final_on_Memory", `func f() { _ = query.From(memTbl).Pipe(query.Final) }`},
		{"04_Prewhere_on_Memory", `func f() { _ = query.From(memTbl).Pipe(query.Prewhere, memTbl.ID.Eq("a")) }`},
		{"05_Sample_on_Memory", `func f() { _ = query.From(memTbl).Pipe(query.Sample, 0.1) }`},
		{"06_SchemaFinal_on_MergeTree", `func f() { _ = schema.Final(mtTbl) }`},
		{"07_SchemaSample_on_Memory", `func f() { _ = schema.Sample(memTbl, 0.5) }`},
		{"08_Write_ComputedCol_in_InsertColumns", `func f() { _ = query.InsertInto(mtTbl).Columns(mtTbl.Computed) }`},
		{"09_Write_ComputedCol_Set", `func f() { _ = mtTbl.Computed.Set("x") }`},
		{"10_Read_EphemeralCol_in_Select", `func f() { _ = query.From(mtTbl).Select(mtTbl.Secret) }`},
		{"11_Filter_EphemeralCol_NoEq", `func f() { _ = mtTbl.Secret.Eq("x") }`},
		{"12_NoMethodPollution_JSONPath", `func f() { _ = mtTbl.Status.JSONPath("a") }`},
		{"13_ExprAdd_OnDecimal", `func f() { _ = expr.Add(mtTbl.Amount, mtTbl.Amount) }`},
		{"14_ExprSub_OnDecimal", `func f() { _ = expr.Sub(mtTbl.Amount, mtTbl.Amount) }`},
		{"15_ExprMul_OnDecimal", `func f() { _ = expr.Mul(mtTbl.Amount, mtTbl.Amount) }`},
		{"16_ExprAdd_OnString", `func f() { _ = expr.Add(mtTbl.ID, mtTbl.ID) }`},
		{"17_ExprAdd_OnBool", `func f() { _ = expr.Add(mtTbl.Flag, mtTbl.Flag) }`},
		{"18_JSONPath_OnInt16", `func f() { _ = expr.JSONPath(mtTbl.Status, schema.Int64(), "k") }`},
		{"19_AddInterval_OnString", `func f() { _ = expr.AddInterval(mtTbl.ID, cktype.MustNewInterval(1, cktype.Second)) }`},
		{"20_ExtractType_OnString", `func f() { _ = expr.ExtractType(mtTbl.ID, schema.Int64()) }`},
		{"21_NoBrokenAggArrayMethod", `func f() { _ = expr.Sum(mtTbl.Status).Array() }`},
		{"22_SumArray_RejectsScalar", `func f() { _ = expr.SumArray(mtTbl.Status) }`},
		{"23_NoRedundantCountIf", `func f() { _ = expr.CountIf(mtTbl.Flag.Eq(true)) }`},
		{"24_NoExplicitRefMethod", `func f() { _ = mtTbl.ID.As("x").Ref() }`},
		{"25_TypeMismatch_Eq", `func f() { _ = mtTbl.Status.Eq("not-an-int") }`},
		{"26_NonConstant_cksql_SQL", `func f(dyn string) { _ = cksql.SQL(dyn) }`},
		{"27_NonEmbedFS_cksql_Embed", `func f() { var fsys fs.FS = os.DirFS("."); _ = cksql.Embed(fsys, "probe.sql") }`},
		{"28_NonConstantPath_cksql_Embed", `func f(fsys embed.FS, p string) { _ = cksql.Embed(fsys, p) }`},
		{"29_NonConstantSep_cksql_Join", `func f(sep string) { _ = cksql.Join(nil, sep) }`},
		{"30_Define_Without_Table", `func f() { type Bad struct { ID schema.Col[string] }; _ = schema.Define("bad", func(t *Bad, d *schema.Def[schema.CapPlain]) { t.ID = d.Col("id", schema.String()) }) }`},
		{"31_RecursiveCTE_Without_RecursiveTable", `func f() { type Bad struct { ID expr.Expr[string] }; _ = query.RecursiveCTE("bad", func(t *Bad, d *query.RecursiveDef) { t.ID = d.Col("id", schema.String()) }, func(t Bad) query.AnyQuery { return query.From(memTbl) }) }`},
		{"32_CosineDistance_Rejects_QBit", `func f() { type V struct { schema.Table[V, schema.CapMergeTree]; V schema.Col[cktype.QBit[cktype.BFloat16]] }; vt := schema.Define("vt", func(t *V, d *schema.Def[schema.CapMergeTree]) { t.V = d.Col("v", schema.QBit(schema.BFloat16(), 4)); d.Engine(schema.MergeTree()) }); _ = expr.CosineDistance(vt.V, []float32{1, 0, 0, 0}) }`},
		{"33_QBit_Rejects_Int8", `func f() { _ = schema.QBit(schema.Int8(), 4) }`},
	}

	tmpDir := t.TempDir()
	goMod := "module negtestmod\n\ngo 1.27\n\nrequire github.com/ecospec/go-ckom v0.0.0\n\nreplace github.com/ecospec/go-ckom => " + modRoot + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pkgDir := filepath.Join(tmpDir, tc.name)
			if err := os.MkdirAll(pkgDir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(pkgDir, "neg.go"), []byte(header+"\n"+tc.body+"\n"), 0o600); err != nil {
				t.Fatalf("write neg.go: %v", err)
			}
			cmd := exec.Command("go", "build", ".")
			cmd.Dir = pkgDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("EXPECTED COMPILE FAILURE for %s, but go build SUCCEEDED!\n%s", tc.name, out)
			}
		})
	}
}
