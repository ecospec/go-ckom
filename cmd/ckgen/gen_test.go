package main

import (
	"bytes"
	"errors"
	"go/format"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "go.mod", "module example.test/schema\n\ngo 1.27\n\nrequire github.com/ecospec/go-ckom v0.0.0\nreplace github.com/ecospec/go-ckom => "+filepath.ToSlash(root)+"\n")
	return dir
}

func put(t *testing.T, dir, name, source string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func generate(t *testing.T, dir string, args ...string) error {
	t.Helper()
	return run(append([]string{"-dir", dir}, args...), io.Discard, io.Discard)
}

func TestGenerateAndCheck(t *testing.T) {
	dir := fixture(t)
	put(t, dir, "schema.go", `package schema

import "github.com/ecospec/go-ckom/schema"

const field = "user_id"

type recordsTable struct {
	schema.Table[recordsTable, schema.CapPlain]
	AccountUUID schema.Col[uint64]
}

var Records = schema.Define("records", func(t *recordsTable, d *schema.Def[schema.CapPlain]) {
	d.Engine(schema.Memory())
	t.AccountUUID = d.Col(field, schema.UInt64())
})
`)
	put(t, dir, "generated.go", "completely broken Go source\n")
	if err := generate(t, dir, "-out", "generated.go"); err != nil {
		t.Fatal(err)
	}
	data := get(t, dir, "generated.go")
	if !bytes.HasPrefix(data, []byte(generatedHeader+"\n")) ||
		!strings.Contains(string(data), "AccountUUID uint64 `ch:\"user_id\" json:\"user_id\"`") ||
		!strings.Contains(string(data), "func RecordsRowPlan()") {
		t.Fatalf("unexpected output:\n%s", data)
	}
	if err := generate(t, dir, "-out", "generated.go", "-check"); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "generated.go", string(data)+"\n")
	if err := generate(t, dir, "-out", "generated.go", "-check"); err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Fatalf("got %v", err)
	}
}

func TestGeneratedModule(t *testing.T) {
	dir := fixture(t)
	if err := os.Mkdir(filepath.Join(dir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "state/state.go", "package context\ntype Status string\n")
	schemaSrc := string(get(t, "testdata", "schema.go.txt"))
	put(t, dir, "schema.go", strings.ReplaceAll(schemaSrc, "\"example.test/schema/state\"", "state \"example.test/schema/state\""))
	put(t, dir, "runtime_test.go", string(get(t, "testdata", "runtime_test.go.txt")))
	if err := generate(t, dir); err != nil {
		t.Fatal(err)
	}
	out := get(t, dir, "ckgen_gen.go")
	if !bytes.HasPrefix(out, []byte(generatedHeader+"\n")) ||
		bytes.Contains(out, []byte("/internal/")) ||
		bytes.Contains(out, []byte("\"reflect\"")) ||
		bytes.Contains(out, []byte(`"github.com/ecospec/go-ckom"`)) {
		t.Fatalf("invalid generated imports or header:\n%s", out)
	}
	if bytes.Contains(out, []byte("TableAliasSelectRow")) {
		t.Fatalf("aliased table should not generate row types:\n%s", out)
	}
	canonical, err := format.Source(out)
	if err != nil || !bytes.Equal(out, canonical) {
		t.Fatalf("generated code is not gofmt canonical: %v", err)
	}
	if bytes.Index(out, []byte("type EmptyTableSelectRow")) > bytes.Index(out, []byte("type TableSelectRow")) {
		t.Fatal("table declarations are not sorted")
	}

	for _, testArgs := range [][]string{
		{"test", "-count=1", "-race", "."},
		{"test", "-count=1", "-tags=purego", "."},
	} {
		cmd := exec.Command("go", testArgs...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if result, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generated module go %v: %v\n%s", testArgs, err, result)
		}
	}

	if err := generate(t, dir, "-check"); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "schema.go", strings.ReplaceAll(string(get(t, dir, "schema.go")), "\"removed\"", "\"irrelevant\""))
	if err := generate(t, dir, "-check"); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "schema.go", strings.ReplaceAll(string(get(t, dir, "schema.go")), "\"message\"", "\"changed\""))
	if err := generate(t, dir, "-check"); err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Fatalf("expected schema drift, got %v", err)
	}
}

func TestExampleCodegenCompatibility(t *testing.T) {
	dir := fixture(t)
	exDir := filepath.Join("..", "..", "examples", "codegen-typed-batch")
	put(t, dir, "schema.go", string(get(t, exDir, "schema.go")))
	put(t, dir, "main.go", "//go:build !ckgen\n\n"+string(get(t, exDir, "main.go")))
	put(t, dir, "example_test.go", string(get(t, exDir, "example_test.go")))
	if err := generate(t, dir, "-out", "generated_schema_gen.go", "-tags", "ckgen"); err != nil {
		t.Fatal(err)
	}
	if err := generate(t, dir, "-out", "generated_schema_gen.go", "-tags", "ckgen", "-check"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated example compatibility test failed: %v\n%s", err, out)
	}
}

func TestFlagsAndTags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		code    int
		message string
	}{
		{[]string{"-help"}, 0, "Usage: ckgen [flags]"},
		{[]string{"-wrong"}, 1, "flag provided but not defined"},
		{[]string{"-out"}, 1, "flag needs an argument"},
		{[]string{"positional"}, 1, "unexpected arguments"},
	} {
		var stderr bytes.Buffer
		if code := command(tc.args, io.Discard, &stderr); code != tc.code || !strings.Contains(stderr.String(), tc.message) {
			t.Errorf("%v returned %d with %s", tc.args, code, &stderr)
		}
	}

	dir := fixture(t)
	put(t, dir, "package.go", "package schema\n")
	put(t, dir, "tagged.go", `//go:build custom

package schema

import dsl "github.com/ecospec/go-ckom/schema"

type flaggedTable struct {
	dsl.Table[flaggedTable, dsl.CapPlain]
	Label dsl.Col[string]
}

var Flagged = dsl.Define("flagged", func(t *flaggedTable, d *dsl.Def[dsl.CapPlain]) {
	d.Engine(dsl.Memory())
	t.Label = d.Col("label", dsl.String())
})
`)
	if err := generate(t, dir); err == nil || !strings.Contains(err.Error(), "no schema.Table") {
		t.Fatalf("expected untagged schema to be omitted, got %v", err)
	}
	absOut := filepath.Join(t.TempDir(), "tagged_gen.go")
	if err := generate(t, dir, "-tags", "custom", "-out", absOut); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(get(t, filepath.Dir(absOut), filepath.Base(absOut)), []byte("FlaggedInsertRow")) {
		t.Fatal("tagged schema was not generated")
	}
	t.Chdir(filepath.Dir(absOut))
	var stderr bytes.Buffer
	if code := command([]string{"-dir", dir, "-tags", "custom", "-out", "./relative.go", "-check"}, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "is missing") {
		t.Fatalf("expected missing output, got %d with %s", code, &stderr)
	}
	if err := generate(t, dir, "-tags", "custom", "-out", "./relative.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("relative.go"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := run([]string{"-tags", "custom"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("ckgen_gen.go"); err != nil {
		t.Fatal(err)
	}
}

func TestPascal(t *testing.T) {
	for in, want := range map[string]string{
		"user_id": "UserID", "uuid": "UUID", "src_ip_v4": "SrcIPv4", "IPv6Address": "IPv6Address",
		"httpURL": "HTTPURL", "JSON response": "JSONResponse", "ttl-sql": "TTLSQL",
		"99th-percentile": "X99thPercentile", "über_wert": "ÜberWert", "###": "",
	} {
		if got := pascal(in); got != want {
			t.Errorf("pascal(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeclarationErrors(t *testing.T) {
	const baseType = `type tbl struct {
	s.Table[tbl, s.CapPlain]
	A s.Col[string]
}
`
	for _, tc := range []struct {
		name, code, message string
	}{
		{"syntax", "var broken = ", "expected"},
		{"type", "var x uint64 = \"no\"", "cannot use"},
		{"missing import", "import _ \"example.test/missing\"", "example.test/missing"},
		{"no tables", "const Label = \"not a table\"", "no schema.Table"},
		{"unresolved", baseType + "var Bad tbl", "cannot resolve table declaration"},
		{"type name collision", baseType + "type AuditSelectRow struct {}\nvar Audit = s.Define(\"audit\", func(*tbl, *s.Def[s.CapPlain]) {})", "generated name"},
		{"table name collision", baseType + "var fooBar = s.Define(\"foo\", func(*tbl, *s.Def[s.CapPlain]) {})\nvar foo_bar = s.Define(\"bar\", func(*tbl, *s.Def[s.CapPlain]) {})", "generated name"},
		{"field collision", baseType + "var T = s.Define(\"x\", func(_ *tbl, d *s.Def[s.CapPlain]) { _ = d.Col(\"id\", s.String()); _ = d.Col(\"ID\", s.String()) })", "generated field"},
		{"duplicate column", baseType + "var T = s.Define(\"x\", func(_ *tbl, d *s.Def[s.CapPlain]) { _ = d.Col(\"dup\", s.String()); _ = d.Col(\"dup\", s.String()) })", "duplicate column"},
		{"dynamic name", baseType + "var T = s.Define(fmt.Sprint(24), func(*tbl, *s.Def[s.CapPlain]) {})", "cannot resolve table name statically"},
		{"dynamic database", baseType + "var T = s.DefineIn(fmt.Sprint(24), \"x\", func(*tbl, *s.Def[s.CapPlain]) {})", "cannot resolve table database"},
		{"dynamic column", baseType + "var T = s.Define(\"x\", func(t *tbl, d *s.Def[s.CapPlain]) { t.A = d.Col(fmt.Sprint(24), s.String()) })", "cannot resolve physical column name"},
		{"dynamic initializer", baseType + "var T = s.Define(\"x\", extInit())\nfunc extInit() func(*tbl, *s.Def[s.CapPlain]) { panic(\"unreachable\") }", "cannot resolve table initializer"},
		{"dynamic col option", baseType + "var T = s.Define(\"x\", func(t *tbl, d *s.Def[s.CapPlain]) { t.A = d.Col(\"a\", s.String(), extOpt()) })\nfunc extOpt() s.ColOption { panic(\"unreachable\") }", "cannot resolve column option"},
		{"dynamic variadic col options", baseType + "var T = s.Define(\"x\", func(t *tbl, d *s.Def[s.CapPlain]) { t.A = d.Col(\"a\", s.String(), extOpts()...) })\nfunc extOpts() []s.ColOption { panic(\"unreachable\") }", "cannot resolve variadic column options"},
		{"dynamic flow", baseType + "var Tbl = s.Define(\"x\", func(t *tbl, d *s.Def[s.CapPlain]) { if len(fmt.Sprint(24)) > 0 { t.A = d.Col(\"col\", s.String()) } })", "cannot resolve schema-changing control flow"},
		{"dynamic helper flow", baseType + "func addA(t *tbl, d *s.Def[s.CapPlain]) { t.A = d.Col(\"col\", s.String()) }\nvar Tbl = s.Define(\"x\", func(t *tbl, d *s.Def[s.CapPlain]) { if len(fmt.Sprint(24)) > 0 { addA(t, d) } })", "cannot resolve schema-changing control flow"},
		{"dynamic init", baseType + "var Tbl tbl\nfunc init() { switch fmt.Sprint(24) { case \"24\": Tbl = s.Define(\"x\", func(*tbl, *s.Def[s.CapPlain]) {}) } }", "cannot resolve schema-changing control flow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := fixture(t)
			source := "package schema\n"
			if strings.Contains(tc.code, "s.") {
				source += "import s \"github.com/ecospec/go-ckom/schema\"\n"
			}
			if strings.Contains(tc.code, "fmt.") {
				source += "import \"fmt\"\n"
			}
			put(t, dir, "schema.go", source+tc.code+"\n")
			if err := generate(t, dir); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("expected %q, got %v", tc.message, err)
			}
		})
	}
}

func TestAtomicOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.go")
	data := []byte("generated")
	if err := writeOutput(path, data, true); err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("got %v", err)
	}
	if err := writeOutput(path, data, false); err != nil {
		t.Fatal(err)
	}
	if stat, err := os.Stat(path); err != nil || stat.Mode().Perm() != 0o644 {
		t.Fatalf("unexpected output mode %v, %v", stat, err)
	}
	when := time.Unix(100_000, 0)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{false, true} {
		if err := writeOutput(path, data, check); err != nil {
			t.Fatal(err)
		}
		stat, err := os.Stat(path)
		if err != nil || !stat.ModTime().Equal(when) {
			t.Fatalf("unchanged output was rewritten: %v, %v", stat, err)
		}
	}
	if err := writeOutput(path, []byte("updated"), true); err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Fatalf("got %v", err)
	}
	if got := get(t, dir, "output.go"); !bytes.Equal(got, data) {
		t.Fatal("check wrote output")
	}
	if err := writeOutput(path, []byte("updated"), false); err != nil {
		t.Fatal(err)
	}
	if got := get(t, dir, "output.go"); string(got) != "updated" {
		t.Fatalf("got %q", got)
	}
	if err := writeOutput(dir, data, false); err == nil {
		t.Fatal("expected read failure for a directory")
	}
	if err := writeOutput(filepath.Join(dir, "missing", "file.go"), data, false); err == nil {
		t.Fatal("expected create failure for absent parent")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := writeOutput(filepath.Join(dir, "forbidden.go"), data, false); !errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		t.Fatalf("expected permission failure, got %v", err)
	}
}

func TestGeneratedHeaderIsIgnored(t *testing.T) {
	dir := fixture(t)
	put(t, dir, "schema.go", `package schema

import s "github.com/ecospec/go-ckom/schema"

type otherTable struct {
	s.Table[otherTable, s.CapPlain]
}

var Other = s.Define("other", func(*otherTable, *s.Def[s.CapPlain]) {})
`)
	put(t, dir, "legacy.go", generatedHeader+"\npackage schema\nimport _ \"example.test/old-import\"\nvar stale =\n")
	if err := generate(t, dir); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(get(t, dir, "ckgen_gen.go"), []byte("type OtherSelectRow")) {
		t.Fatal("legacy generated file interfered with discovery")
	}
}

func TestEmitWithoutSelfImport(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "go.mod", "module "+schemaPath+"\n\ngo 1.27\n")
	put(t, dir, "schema.go", `package schema

type Cap interface{ capMarker() }
type CapPlain struct{}
func (CapPlain) capMarker() {}
type Table[Self any, C Cap] struct{}
type Def[C Cap] struct{}
type Col[T any] struct{}
type Type[T any] struct{}
func Define[Self any, C Cap](string, func(*Self, *Def[C])) Self { var s Self; return s }
func (d *Def[C]) Col[T any](string, Type[T]) Col[T] { return Col[T]{} }
func String() Type[string] { return Type[string]{} }

type selfTable struct {
	Table[selfTable, CapPlain]
	Name Col[string]
}

var Self = Define("self", func(t *selfTable, d *Def[CapPlain]) {
	t.Name = d.Col("name", String())
})
`)
	if err := generate(t, dir); err != nil {
		t.Fatal(err)
	}
	out := get(t, dir, "ckgen_gen.go")
	if bytes.Contains(out, []byte(schemaPath)) || bytes.Contains(out, []byte("schema.")) || !bytes.Contains(out, []byte("...InsertColumn")) {
		t.Fatalf("generated self-import:\n%s", out)
	}
}

func TestNoSchemaFiles(t *testing.T) {
	dir := fixture(t)
	put(t, dir, "ckgen_gen.go", generatedHeader+"\npackage schema\n")
	if err := generate(t, dir); err == nil || !strings.Contains(err.Error(), "no schema source files") {
		t.Fatalf("got %v", err)
	}
}
