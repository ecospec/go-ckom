package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const mockCapture = `{
  "name":"alpha", "title":"Alpha example", "transport":"mock",
  "statements":[
    {"label":"First", "sql":"SELECT 1\r\n-- 'example'", "params":{"z":false,"a":9007199254740993,"m":[1,null],"s":"line\r\nnext"}, "settings":{"b":"two","a":1}, "format":"JSON"},
    {"sql":"SELECT \"~~~ \u0060\u0060\u0060\""}
  ]
}`

const chapterEN = "# Getting Started\r\n\r\nFirst [sentence](../../architecture.md). Another sentence.\r\n\r\n" +
	"## Quick Start\r\n\r\n" +
	"[Other](./02-queries.md#query) [Architecture](../../architecture.md?style=plain#model) [Root](../../../README.md)\r\n" +
	"![Image](<../../assets/two words.png> \"image title\") [Parentheses](../../assets/file(a).png)\r\n" +
	"[Nested `code`](02-queries.md) [File](../../assets/file\\(a\\).png) [Online](https://example.com/a)\r\n" +
	"[Mail](mailto:a@b) [Call](tel:123) [Data](data:hi) [Anchor](#quick-start) [Protocol](//example.com)\r\n" +
	"``[literal](../../unresolved.md) ` token`` and [Outside](../../architecture.md)\r\n" +
	"`[multiline\r\ncode](unresolved.md)` [Outside again](../../architecture.md)\r\n" +
	"\\[escaped](unresolved.md) [inside](../../architecture.md)\r\n\r\n" +
	"~~~go kind=\"package\" id=\"start\"\r\npackage start\r\n// [literal link](../../unresolved.md)\r\n~~~\r\n\r\n" +
	"````markdown\r\n```go\r\n<!-- docgen:example name=\"fiction\" -->\r\n## Fenced heading\r\n````\r\n\r\n" +
	"###### Deep\r\n\r\n<!-- docgen:example name=\"alpha\" -->\r\n"

const chapterZH = "# 入门\n\n## 快速开始\n\n[查询](02-queries.md#查询) [架构](../../architecture.md#model)\n\n" +
	"   ````go id=\"start\" kind=\"package\"\n   package start\n   ````\n\n" +
	"<!-- docgen:example name=\"alpha\" -->\n"

func fixtureFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixtureRead(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fixtureRemove(t *testing.T, root, name string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(name))); err != nil {
		t.Fatal(err)
	}
}

func marked(english, content, translation string) string {
	hash := sha256.Sum256([]byte(strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))))
	return fmt.Sprintf("<!-- src:%s:%x -->\n\n%s", english, hash[:4], translation)
}

func fixtureExample(t *testing.T, root, name, payload string) {
	t.Helper()
	dir := "examples/" + name + "/"
	fixtureFile(t, root, dir+"README.md", "# Example\n\n> A note.\n\nFirst prose line.\nMore [prose](README.md).\n\nAn unrelated paragraph.\n")
	fixtureFile(t, root, dir+"main.go", `package main
import ("fmt"; "os")
func main() {
	if len(os.Args) != 2 || os.Args[1] != "-capture-json" {
		panic("incorrect arguments")
	}
	fmt.Print(`+strconv.Quote(payload)+`)
}
`)
	for _, file := range []string{"example_test.go", "example_e2e_test.go"} {
		fixtureFile(t, root, dir+file, "package main\n")
	}
}

func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fixtureFile(t, root, "go.mod", "module fixture\n\ngo 1.27\n")
	readme := "# Project\n\n[Architecture](docs/architecture.md#model) [Root file](README.zh-CN.md)\n\n```go id=\"readme\"\npackage main\nfunc main() {}\n```\n"
	fixtureFile(t, root, "README.md", readme)
	fixtureFile(t, root, "README.zh-CN.md", marked("README.md", readme, "# 项目\n\n~~~go id=\"readme\"\npackage main\nfunc main() {}\n~~~\n"))
	fixtureFile(t, root, "docs/architecture.md", "# Architecture\n\n[Project](../README.md#project)\n\n~~~go id=\"arch\" kind=\"package\"\npackage arch\n~~~\n")
	fixtureFile(t, root, "docs/src/en/01-setup.md", chapterEN)
	fixtureFile(t, root, "docs/src/zh-hans/01-setup.md", marked("docs/src/en/01-setup.md", chapterEN, chapterZH))
	second := "# Queries\n\n[A query](01-setup.md#quick-start) has a predicate. More text.\n\n## Query\n\n## Quick Start\n"
	fixtureFile(t, root, "docs/src/en/02-queries.md", second)
	fixtureFile(t, root, "docs/src/zh-hans/02-queries.md", marked("docs/src/en/02-queries.md", second, "# 查询\n\n[入门](01-setup.md#入门)\n"))
	fixtureExample(t, root, "zulu", strings.ReplaceAll(mockCapture, "alpha", "zulu"))
	fixtureExample(t, root, "alpha", mockCapture)
	return root
}

func requireText(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, part := range want {
		if !strings.Contains(got, part) {
			t.Errorf("missing %q in:\n%s", part, got)
		}
	}
}

func requireError(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected failure")
	}
	requireText(t, err.Error(), want...)
}

func TestWriteCheckAndDrift(t *testing.T) {
	root := fixture(t)
	var stdout, stderr bytes.Buffer
	if got := command([]string{"--root", root, "--write", "--check-i18n"}, &stdout, &stderr); got != 0 {
		t.Fatalf("write exited %d: %s", got, &stderr)
	}
	args := []string{"--root", root, "--check"}
	if err := run(args, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	ref := "docs/reference/01-setup.md"
	original := fixtureRead(t, root, ref)
	fixtureFile(t, root, ref, strings.Replace(original, "# Getting Started", "# Changed", 1))
	fixtureRemove(t, root, "docs/llms.txt")
	fixtureFile(t, root, "docs/reference/stale/obsolete.md", "# Obsolete\n")
	fixtureFile(t, root, "docs/reference/keep.txt", "keep\n")
	fixtureFile(t, root, "examples/no-entrypoint/README.md", "# Not runnable\n")

	err := run(args, io.Discard, io.Discard)
	requireError(t, err, ref+":3: stale", `- "# Changed"`, `+ "# Getting Started"`,
		"docs/llms.txt:1: missing", "docs/reference/stale/obsolete.md:1: extra",
		"examples/no-entrypoint/main.go:1: example directory is missing")
	requireText(t, fixtureRead(t, root, ref), "# Changed")
	fixtureRemove(t, root, "examples/no-entrypoint")
	if err := run([]string{"--root", root, "--write"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := fixtureRead(t, root, ref); got != original {
		t.Fatal("regenerating did not restore the original bytes")
	}
	if _, err := os.Stat(filepath.Join(root, "docs/reference/stale/obsolete.md")); !os.IsNotExist(err) {
		t.Fatalf("stale reference still present: %v", err)
	}
	requireText(t, fixtureRead(t, root, "docs/reference/keep.txt"), "keep")
	if err := run(args, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestRenderAll(t *testing.T) {
	root := fixture(t)
	files, err := RenderAll(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 7 {
		t.Fatalf("rendered %d files, want 7", len(files))
	}
	for name, data := range files {
		if bytes.Contains(data, []byte("\r\n")) || !bytes.HasSuffix(data, []byte("\n")) {
			t.Errorf("%s does not have normalized LF line endings", name)
		}
	}
	page := string(files["docs/reference/01-setup.md"])
	requireText(t, page, generated+"\n\n# Getting Started",
		"(02-queries.md#query)", "(../architecture.md?style=plain#model)", "(../../README.md)",
		`(<../assets/two%20words.png> "image title")`, "(../assets/file%28a%29.png)",
		"(https://example.com/a)", "(mailto:a@b)", "(tel:123)", "(data:hi)", "(#quick-start)", "(//example.com)",
		"``[literal](../../unresolved.md) ` token`` and [Outside](../architecture.md)",
		"`[multiline\ncode](unresolved.md)` [Outside again](../architecture.md)",
		"\\[escaped](unresolved.md) [inside](../architecture.md)",
		"~~~go\npackage start\n// [literal link](../../unresolved.md)\n~~~", "## Fenced heading",
		"<!-- docgen:example name=\"fiction\" -->", "(../../examples/alpha/)")
	if strings.Contains(page, `id="start"`) || strings.Contains(page, `docgen:example name="alpha"`) {
		t.Errorf("unprocessed source tags in:\n%s", page)
	}
	en := string(files["docs/reference.md"])
	requireText(t, en, "- [Getting Started](#getting-started)\n- [Queries](#queries)", "\n## Getting Started\n",
		"\n### Quick Start\n", "\n###### Deep\n", "\n## Fenced heading\n",
		"(reference/02-queries.md#query)", "(architecture.md?style=plain#model)", "(../README.md)",
		"(../examples/alpha/)")
	zh := string(files["docs/zh-hans/reference.md"])
	requireText(t, zh, "- [入门](#入门)", "\n## 入门\n\n### 快速开始\n",
		"(../src/zh-hans/02-queries.md#查询)", "(../architecture.md#model)",
		"   ````go\n", "(../../examples/alpha/)")
	if strings.Contains(zh, "<!-- src:") {
		t.Errorf("translation markers leaked into:\n%s", zh)
	}
	index := string(files["docs/examples/index.md"])
	requireText(t, index, "## Alpha example\n\nFirst prose line. More [prose](../../examples/alpha/README.md).",
		"(../../examples/alpha/main.go)", "(../../examples/alpha/example_test.go)", "(../../examples/alpha/example_e2e_test.go)",
		"go run ./examples/alpha -capture-json", "go test -race ./examples/alpha", "go test -tags=e2e ./examples/alpha",
		"`mock`", "```sql\nSELECT 1\n-- 'example'\n-- param a = 9007199254740993\n-- param m = [1,null]\n-- param s = line\\nnext\n-- param z = false\n-- setting a = 1\n-- setting b = two\n-- format = JSON\n```",
		"~~~~sql\nSELECT \"~~~ ```\"\n~~~~")
	if strings.Index(index, "examples/alpha/main.go") >= strings.Index(index, "examples/zulu/main.go") {
		t.Errorf("examples out of order:\n%s", index)
	}
	llms := string(files["docs/llms.txt"])
	requireText(t, llms, "go get github.com/ecospec/go-ckom", "## Packages",
		"(../cktype/)", "(../expr/)", "(../schema/)", "(../query/)", "(../cksql/)", "(../ckadmin/)",
		"(../ckexec/)", "(../ckexec/ckotel/)", "(../ckexec/native/)", "(../ckexec/ckhttp/)", "(../ckexec/stdsql/)",
		"(../contrib/otel/)", "(../contrib/clickhousev2/)", "(../contrib/chgo/)",
		"(reference/01-setup.md): First sentence. Covers Quick Start.",
		"(reference/02-queries.md): A query has a predicate.",
		"(architecture.md)", "(reference.md)", "(zh-hans/reference.md)",
		"## Examples", "(examples/index.md)", "(../examples/alpha/)", "(../examples/zulu/)",
		"## Optional", "(llms-full.txt)", "(../README.md)", "(../README.zh-CN.md)", "(../e2e/README.md)")
	full := string(files["docs/llms-full.txt"])
	requireText(t, full, "# Project", "[Architecture](architecture.md#model)", "[Root file](../README.zh-CN.md)",
		"# Architecture", "[Project](../README.md#project)", en[len(generated)+2:],
		"# go-ckom Examples", "(../examples/alpha/example_test.go)", "(../examples/alpha/README.md)")
	if strings.Contains(full, `id="readme"`) || strings.Contains(full, `kind="package"`) {
		t.Error("go fence attributes leaked into the full bundle")
	}
}

func TestRenderFailures(t *testing.T) {
	for _, tc := range []struct{ name, file, change, want string }{
		{"missing English", enSource, "", "docs/src/en"},
		{"empty English", enSource + "/01-setup.md", "#", "missing H1"},
		{"missing Chinese", zhSource, "", "docs/src/zh-hans"},
		{"missing README", "README.md", "", "README.md"},
		{"missing architecture", "docs/architecture.md", "", "docs/architecture.md"},
		{"unknown English example", enSource + "/01-setup.md", "# Title\n<!-- docgen:example name=\"unknown\" -->\n", "01-setup.md:2: unknown example"},
		{"unknown Chinese example", zhSource + "/01-setup.md", "# 标题\n<!-- docgen:example name=\"unknown\" -->\n", "01-setup.md:2: unknown example"},
		{"unknown README example", "README.md", "# Title\n<!-- docgen:example name=\"unknown\" -->\n", "README.md:2: unknown example"},
		{"unknown architecture example", "docs/architecture.md", "# Title\n<!-- docgen:example name=\"unknown\" -->\n", "architecture.md:2: unknown example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fixture(t)
			if tc.change == "" {
				fixtureRemove(t, root, tc.file)
			} else {
				fixtureFile(t, root, tc.file, tc.change)
			}
			_, err := RenderAll(t.Context(), root)
			requireError(t, err, tc.want)
		})
	}
	t.Run("no chapters", func(t *testing.T) {
		root := fixture(t)
		fixtureRemove(t, root, zhSource+"/01-setup.md")
		fixtureRemove(t, root, zhSource+"/02-queries.md")
		_, err := RenderAll(t.Context(), root)
		requireError(t, err, "no Markdown chapters")
	})
}

func TestI18n(t *testing.T) {
	root := fixture(t)
	if err := run([]string{"--root", root, "--check-i18n"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	const translated = "docs/src/zh-hans/01-setup.md"
	original := fixtureRead(t, root, translated)
	for _, tc := range []struct{ name, before, after, want string }{
		{"hash", "src:docs/src/en/01-setup.md:", "src:docs/src/en/01-setup.md:bad", "missing <!-- src:"},
		{"path", "src:docs/src/en/", "src:docs/src/other/", "source marker names"},
		{"missing marker", "<!-- src:", "<!-- other:", "missing <!-- src:"},
		{"moved marker", "id=\"start\"", "id=\"other\"", "Go fence ID mismatch"},
		{"untagged fence", "id=\"start\"", "", "Go fence lacks id"},
		{"example marker", "name=\"alpha\"", "name=\"zulu\"", "example marker mismatch"},
		{"duplicate fence", "   ````\n", "   ````\n\n```go id=\"start\"\npackage b\n```\n", "duplicate Go fence id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureFile(t, root, translated, strings.Replace(original, tc.before, tc.after, 1))
			requireError(t, checkI18n(root), translated, tc.want)
		})
	}
	t.Run("marker after H2 or inside a fence", func(t *testing.T) {
		marker, _, _ := strings.Cut(original, "\n")
		fixtureFile(t, root, translated, "~~~markdown\n"+marker+"\n~~~\n"+chapterZH+"\n"+marker+"\n")
		requireError(t, checkI18n(root), translated, "missing <!-- src:")
		fixtureFile(t, root, translated, marker+"\n"+original)
		requireError(t, checkI18n(root), translated, "duplicate source marker")
	})
	t.Run("hash mismatch", func(t *testing.T) {
		fixtureFile(t, root, translated, original)
		fixtureFile(t, root, "docs/src/en/01-setup.md", chapterEN+"\nChanged.\n")
		requireError(t, checkI18n(root), translated, "source hash mismatch", "docs/src/en/01-setup.md")
		fixtureFile(t, root, "docs/src/en/01-setup.md", chapterEN)
	})
	t.Run("missing and surplus files", func(t *testing.T) {
		fixtureRemove(t, root, translated)
		fixtureFile(t, root, zhSource+"/03-surplus.md", "# Surplus\n")
		requireError(t, checkI18n(root), translated, "missing translation", "03-surplus.md", "surplus translation")
		fixtureRemove(t, root, zhSource)
		requireError(t, checkI18n(root), translated, "missing translation")
	})
	t.Run("README is required", func(t *testing.T) {
		fixtureRemove(t, root, "README.zh-CN.md")
		requireError(t, checkI18n(root), "README.zh-CN.md")
	})
}

func TestCLI(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 1, "specify --write, --check, or --check-i18n"},
		{[]string{"--write", "--check"}, 1, "cannot be combined"},
		{[]string{"--help"}, 0, "Usage: docgen"},
		{[]string{"--bogus"}, 1, "flag provided but not defined"},
		{[]string{"--root"}, 1, "flag needs an argument"},
		{[]string{"--check", "extra"}, 1, "unexpected arguments"},
		{[]string{"--root", t.TempDir(), "--check"}, 1, "docs/src/en"},
		{[]string{"--root", t.TempDir(), "--check-i18n"}, 1, "docs/src/en"},
	} {
		var stderr bytes.Buffer
		if got := command(tc.args, io.Discard, &stderr); got != tc.code {
			t.Errorf("command %q exited %d, want %d", tc.args, got, tc.code)
		}
		requireText(t, stderr.String(), tc.want)
	}
}

func TestDecodeCapture(t *testing.T) {
	capture, err := decodeCapture([]byte(mockCapture), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if value := capture.Statements[0].Params["a"]; value != json.Number("9007199254740993") {
		t.Errorf("value = %#v, want an exact json.Number", value)
	}
	if format := capture.Statements[0].Format; format != "JSON" {
		t.Errorf("format = %q, want JSON", format)
	}
	for _, tc := range []struct{ data, name, want string }{
		{"{", "alpha", "decode capture JSON"},
		{mockCapture + " {}", "alpha", "unexpected data"},
		{mockCapture, "other", "does not match directory"},
		{`{"name":"alpha"}`, "alpha", "requires a title, transport"},
		{`{"name":"alpha","title":"A","transport":"http","statements":[{"sql":" "}]}`, "alpha", "statement 1 has empty SQL"},
	} {
		_, err := decodeCapture([]byte(tc.data), tc.name)
		requireError(t, err, tc.want)
	}
}

func TestCaptureFailures(t *testing.T) {
	for _, tc := range []struct{ file, content, want string }{
		{"README.md", "", "README.md"},
		{"README.md", "# Example\n\n- Only a list\n", "missing prose"},
		{"example_test.go", "", "example_test.go"},
		{"example_e2e_test.go", "", "example_e2e_test.go"},
		{"main.go", "this is not a Go package", "capture failed"},
		{"main.go", "package main; func main() {}", "decode capture JSON"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			root := t.TempDir()
			fixtureFile(t, root, "go.mod", "module fixture\n\ngo 1.27\n")
			fixtureExample(t, root, "alpha", mockCapture)
			name := "examples/alpha/" + tc.file
			if tc.content == "" {
				fixtureRemove(t, root, name)
			} else {
				fixtureFile(t, root, name, tc.content)
			}
			_, err := captureAllExamples(t.Context(), root)
			requireError(t, err, tc.want)
		})
	}
	_, err := captureAllExamples(t.Context(), t.TempDir())
	requireError(t, err, "examples")
}

func TestCaptureRealExamples(t *testing.T) {
	root := filepath.Join("..", "..")
	first, err := captureAllExamples(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 18 {
		t.Fatalf("captured %d examples, want 18", len(first))
	}
	var names []string
	for _, example := range first {
		names = append(names, example.Name)
		if example.Summary == "" || example.Title == "" || example.Transport == "" || len(example.Statements) == 0 {
			t.Errorf("empty capture metadata: %+v", example)
		}
		for _, stmt := range example.Statements {
			if strings.TrimSpace(stmt.SQL) == "" {
				t.Errorf("%s: empty SQL", example.Name)
			}
		}
	}
	if !slices.IsSorted(names) {
		t.Errorf("unsorted examples: %v", names)
	}
	next, err := captureAllExamples(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	for i, example := range first {
		if i >= len(next) || !reflect.DeepEqual(example, next[i]) {
			t.Errorf("%s: capture payload changed between runs", example.Name)
		}
	}
}

func TestExtractGenericMethods(t *testing.T) {
	root := fixture(t)
	fixtureFile(t, root, "expr/expr.go", `// Package expr provides typed expressions.
package expr

type Expr[T any] struct{}

// Cast casts Expr[T] into Expr[U].
func (e Expr[T]) Cast[U any](target string) Expr[U] { return Expr[U]{} }
`)
	fixtureFile(t, root, "query/query.go", `// Package query provides immutable queries.
package query

type Query[C any] struct{}

// Pipe applies a capability-checked modifier.
func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C] { return q }
`)
	fixtureFile(t, root, "ckexec/block.go", `// Package ckexec executes compiled plans.
package ckexec

type InsertBlock struct{}
type ColWriter[T any] struct{}

// Col binds a typed column writer.
func (b *InsertBlock) Col[T any](name string) (*ColWriter[T], error) { return nil, nil }
`)

	files, err := RenderAll(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	api := string(files["docs/api.md"])
	requireText(t, api,
		"## Go 1.27 Generic Methods",
		"func (e Expr[T]) Cast[U any](target string) Expr[U]",
		"func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C]",
		"func (b *InsertBlock) Col[T any](name string) (*ColWriter[T], error)",
	)
	requireText(t, string(files["docs/llms.txt"]), "(api.md)")
}

func TestExtractRealRepoAPI(t *testing.T) {
	root := filepath.Join("..", "..")
	pkgs, err := extractAPI(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != len(v2PackageSpecs) {
		t.Fatalf("extracted %d packages, want %d", len(pkgs), len(v2PackageSpecs))
	}
	rendered := renderAPI(pkgs)
	requireText(t, rendered,
		"github.com/ecospec/go-ckom/cktype",
		"github.com/ecospec/go-ckom/expr",
		"github.com/ecospec/go-ckom/schema",
		"github.com/ecospec/go-ckom/query",
		"github.com/ecospec/go-ckom/cksql",
		"github.com/ecospec/go-ckom/ckadmin",
		"github.com/ecospec/go-ckom/ckexec",
		"github.com/ecospec/go-ckom/ckexec/ckotel",
		"github.com/ecospec/go-ckom/ckexec/native",
		"github.com/ecospec/go-ckom/ckexec/ckhttp",
		"github.com/ecospec/go-ckom/ckexec/stdsql",
		"github.com/ecospec/go-ckom/contrib/otel",
		"github.com/ecospec/go-ckom/contrib/clickhousev2",
		"github.com/ecospec/go-ckom/contrib/chgo",
		"func (e Expr[T]) Cast[U any](typ cktype.Type[U]) Expr[U]",
		"func (e Expr[T]) TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]]",
		"func (d *Def[C]) Col[T any](name string, typ cktype.Type[T], opts ...ColOption) Col[T]",
		"func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C]",
		"func (c TableCTE) Col[T any](col expr.TypedExpr[T]) expr.Expr[T]",
		"func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error)",
		"func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T)",
	)
}
