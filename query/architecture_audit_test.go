package query_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestArchitectureDAGAndSymbols verifies strict Layer 1-3 dependency boundaries
// via `go list -deps` and reports AST-verified exported symbol counts.
func TestArchitectureDAGAndSymbols(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	modRoot := filepath.Dir(cwd)

	corePkgs := []string{
		"github.com/ecospec/go-ckom/cktype",
		"github.com/ecospec/go-ckom/internal/bufpool",
		"github.com/ecospec/go-ckom/internal/sqllex",
		"github.com/ecospec/go-ckom/internal/chtype",
		"github.com/ecospec/go-ckom/internal/ast",
		"github.com/ecospec/go-ckom/expr",
		"github.com/ecospec/go-ckom/schema",
		"github.com/ecospec/go-ckom/query",
		"github.com/ecospec/go-ckom/cksql",
		"github.com/ecospec/go-ckom/ckadmin",
	}
	forbiddenTransitive := map[string]bool{
		"net":                 true,
		"net/http":            true,
		"crypto/tls":          true,
		"crypto/x509":         true,
		"database/sql":        true,
		"database/sql/driver": true,
		"log/slog":            true,
		"github.com/ecospec/go-ckom":               true,
		"github.com/ecospec/go-ckom/ckexec":        true,
		"github.com/ecospec/go-ckom/internal/pool": true,
	}
	forbiddenDirect := map[string]bool{
		"unsafe": true,
	}

	for _, pkg := range corePkgs {
		cmd := exec.Command("go", "list", "-deps", pkg)
		cmd.Dir = modRoot
		cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s failed: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			dep = strings.TrimSpace(dep)
			if forbiddenTransitive[dep] {
				t.Fatalf("DAG VIOLATION: %s transitively imports forbidden package %q", pkg, dep)
			}
		}

		cmdDir := exec.Command("go", "list", "-f", "{{range .Imports}}{{.}}\n{{end}}", pkg)
		cmdDir.Dir = modRoot
		cmdDir.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		dirOut, err := cmdDir.CombinedOutput()
		if err != nil {
			t.Fatalf("go list direct imports %s: %v", pkg, err)
		}
		for _, imp := range strings.Split(strings.TrimSpace(string(dirOut)), "\n") {
			imp = strings.TrimSpace(imp)
			if forbiddenTransitive[imp] || forbiddenDirect[imp] {
				t.Fatalf("DAG VIOLATION: %s directly imports forbidden package %q", pkg, imp)
			}
			if pkg == "github.com/ecospec/go-ckom/cksql" && imp == "reflect" {
				t.Fatalf("DAG VIOLATION: cksql must not import reflect")
			}
		}
	}

	// Verify strict downward layering between Layers 2 and 3.
	layerDisallowed := map[string][]string{
		"github.com/ecospec/go-ckom/expr": {
			"github.com/ecospec/go-ckom/schema",
			"github.com/ecospec/go-ckom/query",
			"github.com/ecospec/go-ckom/cksql",
			"github.com/ecospec/go-ckom/ckadmin",
		},
		"github.com/ecospec/go-ckom/schema": {
			"github.com/ecospec/go-ckom/query",
			"github.com/ecospec/go-ckom/cksql",
			"github.com/ecospec/go-ckom/ckadmin",
		},
		"github.com/ecospec/go-ckom/query": {
			"github.com/ecospec/go-ckom/cksql",
			"github.com/ecospec/go-ckom/ckadmin",
		},
	}
	for pkg, disallowed := range layerDisallowed {
		cmd := exec.Command("go", "list", "-deps", pkg)
		cmd.Dir = modRoot
		cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v", pkg, err)
		}
		deps := make(map[string]bool)
		for _, d := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			deps[strings.TrimSpace(d)] = true
		}
		for _, bad := range disallowed {
			if deps[bad] {
				t.Fatalf("LAYER VIOLATION: %s depends on %s", pkg, bad)
			}
		}
	}

	// Report AST-verified per-package exported symbol counts.
	publicDirs := []string{"cktype", "expr", "schema", "query", "cksql", "ckadmin"}
	totalSymbols := 0
	for _, rel := range publicDirs {
		counts := countExportedSymbols(t, filepath.Join(modRoot, rel))
		total := counts.types + counts.funcs + counts.methods + counts.constsVars
		totalSymbols += total
		t.Logf("SYMBOLS %-10s types=%3d funcs=%3d methods=%3d consts/vars=%3d TOTAL=%3d",
			rel, counts.types, counts.funcs, counts.methods, counts.constsVars, total)
	}
	t.Logf("SYMBOLS LAYERS 1-3 TOTAL = %d", totalSymbols)
}

type symCounts struct {
	types      int
	funcs      int
	methods    int
	constsVars int
}

func countExportedSymbols(t *testing.T, dir string) symCounts {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var files []string
	for _, e := range entries {
		nm := e.Name()
		if !e.IsDir() && strings.HasSuffix(nm, ".go") && !strings.HasSuffix(nm, "_test.go") {
			files = append(files, filepath.Join(dir, nm))
		}
	}
	sort.Strings(files)
	var c symCounts
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv != nil && len(d.Recv.List) > 0 {
					c.methods++
				} else {
					c.funcs++
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							c.types++
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.IsExported() {
								c.constsVars++
							}
						}
					}
				}
			}
		}
	}
	return c
}
