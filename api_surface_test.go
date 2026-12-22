package ckom

import (
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

var updateAPI = flag.Bool("update-api", false, "rewrite testdata/exported_api.txt from the current source")

const exportedAPIFile = "testdata/exported_api.txt"

// TestExportedAPI pins the names this package exports. Every exported name is
// a compatibility promise, so adding or removing one has to show up as a
// reviewed change to the list, not as a side effect of another change.
//
// The list holds top-level identifiers and methods. Methods on unexported
// types are included because embedding can promote them. Struct fields and
// signatures are not tracked.
func TestExportedAPI(t *testing.T) {
	got := exportedAPI(t)
	if *updateAPI {
		if err := os.WriteFile(exportedAPIFile, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile(exportedAPIFile)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(string(data)), "\n")
	slices.Sort(want)
	var diff []string
	for _, name := range got {
		if _, ok := slices.BinarySearch(want, name); !ok {
			diff = append(diff, "+ "+name)
		}
	}
	for _, name := range want {
		if _, ok := slices.BinarySearch(got, name); !ok {
			diff = append(diff, "- "+name)
		}
	}
	if len(diff) != 0 {
		t.Fatalf("exported API changed (%d names, was %d):\n%s\n\nIf the change is intended, run\n\tgo test -run TestExportedAPI -update-api .\nand commit %s.",
			len(got), len(want), strings.Join(diff, "\n"), exportedAPIFile)
	}
}

func exportedAPI(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			names = appendExported(names, decl)
		}
	}
	slices.Sort(names)
	return names
}

func appendExported(names []string, decl ast.Decl) []string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if !d.Name.IsExported() {
			break
		}
		if d.Recv == nil {
			return append(names, "func "+d.Name.Name)
		}
		return append(names, "method "+receiverName(d.Recv.List[0].Type)+"."+d.Name.Name)
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if s.Name.IsExported() {
					names = append(names, "type "+s.Name.Name)
				}
			case *ast.ValueSpec:
				for _, ident := range s.Names {
					if ident.IsExported() {
						names = append(names, strings.ToLower(d.Tok.String())+" "+ident.Name)
					}
				}
			}
		}
	}
	return names
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return receiverName(e.X)
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	case *ast.Ident:
		return e.Name
	}
	return ""
}
