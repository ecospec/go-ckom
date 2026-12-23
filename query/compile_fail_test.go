package query_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompileFailProofs compiles 27 real negative Go programs against this module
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
	t.ID = d.Col("id", schema.String())
	t.Status = d.Col("status", schema.Int16())
	t.Amount = d.Col("amount", schema.Decimal128(18))
	t.Flag = d.Col("flag", schema.Bool())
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

	cases := []struct {
		name string
		body string
	}{
		{
			name: "01_Final_on_MergeTree",
			body: `func f() { _ = query.From(mtTbl).Pipe(query.Final) }`,
		},
		{
			name: "02_Final_on_Distributed_MergeTree",
			body: `func f() { _ = query.From(distMTTbl).Pipe(query.Final) }`,
		},
		{
			name: "03_Final_on_Memory",
			body: `func f() { _ = query.From(memTbl).Pipe(query.Final) }`,
		},
		{
			name: "04_Prewhere_on_Memory",
			body: `func f() { _ = query.From(memTbl).Pipe(query.Prewhere, memTbl.ID.Eq("a")) }`,
		},
		{
			name: "05_Sample_on_Memory",
			body: `func f() { _ = query.From(memTbl).Pipe(query.Sample, 0.1) }`,
		},
		{
			name: "06_SchemaFinal_on_MergeTree",
			body: `func f() { _ = schema.Final(mtTbl) }`,
		},
		{
			name: "07_SchemaSample_on_Memory",
			body: `func f() { _ = schema.Sample(memTbl, 0.5) }`,
		},
		{
			name: "08_Write_ComputedCol_in_InsertColumns",
			body: `func f() { _ = query.InsertInto(mtTbl).Columns(mtTbl.Computed) }`,
		},
		{
			name: "09_Write_ComputedCol_Set_NoSuchMethod",
			body: `func f() { _ = mtTbl.Computed.Set("x") }`,
		},
		{
			name: "10_Read_EphemeralCol_in_Select",
			body: `func f() { _ = query.From(mtTbl).Select(mtTbl.Secret) }`,
		},
		{
			name: "11_Filter_EphemeralCol_NoEqMethod",
			body: `func f() { _ = mtTbl.Secret.Eq("x") }`,
		},
		{
			name: "12_NoMethodPollution_Int16_JSONPath",
			body: `func f() { _ = mtTbl.Status.JSONPath("a") }`,
		},
		{
			name: "13_NoMethodPollution_ExprAdd_OnDecimal",
			body: `func f() { _ = expr.Add(mtTbl.Amount, mtTbl.Amount) }`,
		},
		{
			name: "14_NoMethodPollution_ExprSub_OnDecimal",
			body: `func f() { _ = expr.Sub(mtTbl.Amount, mtTbl.Amount) }`,
		},
		{
			name: "15_NoMethodPollution_ExprMul_OnDecimal",
			body: `func f() { _ = expr.Mul(mtTbl.Amount, mtTbl.Amount) }`,
		},
		{
			name: "16_NoMethodPollution_ExprAdd_OnString",
			body: `func f() { _ = expr.Add(mtTbl.ID, mtTbl.ID) }`,
		},
		{
			name: "17_NoMethodPollution_ExprAdd_OnBool",
			body: `func f() { _ = expr.Add(mtTbl.Flag, mtTbl.Flag) }`,
		},
		{
			name: "18_NoMethodPollution_JSONPath_OnInt16",
			body: `func f() { _ = expr.JSONPath(mtTbl.Status, schema.Int64(), "k") }`,
		},
		{
			name: "19_NoMethodPollution_AddInterval_OnString",
			body: `func f() { _ = expr.AddInterval(mtTbl.ID, cktype.MustNewInterval(1, cktype.Second)) }`,
		},
		{
			name: "20_NoMethodPollution_ExtractType_OnString",
			body: `func f() { _ = expr.ExtractType(mtTbl.ID, schema.Int64()) }`,
		},
		{
			name: "21_NoBrokenAggArrayMethod",
			body: `func f() { _ = expr.Sum(mtTbl.Status).Array() }`,
		},
		{
			name: "22_SumArray_RejectsScalar",
			body: `func f() { _ = expr.SumArray(mtTbl.Status) }`,
		},
		{
			name: "23_NoRedundantCountIf",
			body: `func f() { _ = expr.CountIf(mtTbl.Flag.Eq(true)) }`,
		},
		{
			name: "24_NoExplicitRefMethod",
			body: `func f() { _ = mtTbl.ID.As("x").Ref() }`,
		},
		{
			name: "25_TypeMismatch_Eq_Int16_vs_String",
			body: `func f() { _ = mtTbl.Status.Eq("not-an-int") }`,
		},
		{
			name: "26_NonConstant_cksql_SQL",
			body: `func f(dyn string) { _ = cksql.SQL(dyn) }`,
		},
		{
			name: "27_NonEmbedFS_Rejected_By_cksql_Embed",
			body: `func f() {
				var fsys fs.FS = os.DirFS(".")
				_ = cksql.Embed(fsys, "probe.sql")
			}`,
		},
		{
			name: "28_NonConstantPath_Rejected_By_cksql_Embed",
			body: `func f(fsys embed.FS, p string) { _ = cksql.Embed(fsys, p) }`,
		},
		{
			name: "29_NonConstantSep_Rejected_By_cksql_Join",
			body: `func f(sep string) { _ = cksql.Join(nil, sep) }`,
		},
		{
			name: "30_Define_Without_Embedded_Table",
			body: `func f() {
				type Bad struct { ID schema.Col[string] }
				_ = schema.Define("bad", func(t *Bad, d *schema.Def[schema.CapPlain]) { t.ID = d.Col("id", schema.String()) })
			}`,
		},
		{
			name: "31_RecursiveCTE_Without_Embedded_RecursiveTable",
			body: `func f() {
				type BadRec struct { ID expr.Expr[string] }
				_ = query.RecursiveCTE("bad", func(t *BadRec, d *query.RecursiveDef) { t.ID = d.Col("id", schema.String()) }, func(t BadRec) query.AnyQuery { return query.From(memTbl) })
			}`,
		},
		{
			name: "32_CosineDistance_Rejects_QBit",
			body: `func f() {
				type VecTbl struct {
					schema.Table[VecTbl, schema.CapMergeTree]
					V schema.Col[cktype.QBit[cktype.BFloat16]]
				}
				vt := schema.Define("vt", func(t *VecTbl, d *schema.Def[schema.CapMergeTree]) {
					t.V = d.Col("v", schema.QBit(schema.BFloat16(), 4))
					d.Engine(schema.MergeTree())
				})
				_ = expr.CosineDistance(vt.V, []float32{1, 0, 0, 0})
			}`,
		},
		{
			name: "33_QBit_Rejects_Int8",
			body: `func f() {
				_ = schema.QBit(schema.Int8(), 4)
			}`,
		},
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
			src := header + "\n" + tc.body + "\n"
			if err := os.WriteFile(filepath.Join(pkgDir, "neg.go"), []byte(src), 0o600); err != nil {
				t.Fatalf("write neg.go: %v", err)
			}
			cmd := exec.Command("go", "build", ".")
			cmd.Dir = pkgDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("EXPECTED COMPILE FAILURE for %s, but go build SUCCEEDED!", tc.name)
			}
			t.Logf("PASS compile-fail (%s): %s", tc.name, strings.TrimSpace(string(out)))
		})
	}
}
