package ckom

import (
	"flag"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var updateAPI = flag.Bool("update-api", false, "rewrite testdata/exported_api.txt from the current source")

const exportedAPIFile = "testdata/exported_api.txt"

func TestRootZeroDependencyModule(t *testing.T) {
	goMod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for line := range strings.SplitSeq(string(goMod), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "require" || strings.HasPrefix(trimmed, "require ") || strings.HasPrefix(trimmed, "require(") {
			t.Fatalf("root go.mod must have zero require directives, found %q", line)
		}
	}

	out, err := runGo(t, "", "list", "-m", "all")
	if err != nil {
		t.Fatalf("go list -m all: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(out); got != "github.com/ecospec/go-ckom" {
		t.Fatalf("go list -m all = %q, want %q", got, "github.com/ecospec/go-ckom")
	}

	rootImps, err := runGo(t, "", "list", "-f", `{{join .Imports "\n"}}`, ".")
	if err != nil {
		t.Fatalf("go list root imports: %v\n%s", err, rootImps)
	}
	if trimmed := strings.TrimSpace(rootImps); trimmed != "" {
		t.Fatalf("root package ckom must have zero imports, got:\n%s", trimmed)
	}

	for _, obsolete := range []string{"fn", "sqlcompat", "otel", "internal/ir", "internal/irbridge"} {
		if _, err := os.Stat(obsolete); err == nil || !os.IsNotExist(err) {
			t.Fatalf("obsolete directory %q still exists (err=%v)", obsolete, err)
		}
	}
}

func TestStrictUnidirectionalDAG(t *testing.T) {
	const mod = "github.com/ecospec/go-ckom"
	allPkgs := []string{
		mod,
		mod + "/cktype",
		mod + "/internal/bufpool",
		mod + "/internal/sqllex",
		mod + "/internal/chtype",
		mod + "/internal/ast",
		mod + "/expr",
		mod + "/schema",
		mod + "/query",
		mod + "/cksql",
		mod + "/ckadmin",
		mod + "/ckexec",
		mod + "/ckexec/ckotel",
		mod + "/ckexec/native",
		mod + "/ckexec/ckhttp",
		mod + "/ckexec/stdsql",
	}

	args := append([]string{"list", "-f", `{{.ImportPath}}|{{join .Imports ","}}|{{join .Deps ","}}`}, allPkgs...)
	out, err := runGo(t, "", args...)
	if err != nil {
		t.Fatalf("go list DAG inspection: %v\n%s", err, out)
	}

	type pkgMeta struct {
		imports map[string]bool
		deps    map[string]bool
	}
	metaByPkg := make(map[string]pkgMeta, len(allPkgs))
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			t.Fatalf("unexpected go list output line: %q", line)
		}
		meta := pkgMeta{
			imports: splitCSVSet(parts[1]),
			deps:    splitCSVSet(parts[2]),
		}
		metaByPkg[parts[0]] = meta
	}

	// Only ckexec/stdsql may import database/sql or database/sql/driver.
	for _, pkg := range allPkgs {
		meta, ok := metaByPkg[pkg]
		if !ok {
			t.Fatalf("missing go list info for %s", pkg)
		}
		hasSQL := meta.deps["database/sql"] || meta.deps["database/sql/driver"]
		if pkg == mod+"/ckexec/stdsql" {
			if !meta.imports["database/sql"] || !meta.imports["database/sql/driver"] {
				t.Fatalf("expected %s to import database/sql and database/sql/driver", pkg)
			}
		} else if hasSQL {
			t.Fatalf("DAG VIOLATION: %s must not import database/sql or database/sql/driver", pkg)
		}
	}

	// Strict lower-layer isolation (Layers 1-3 + pure compiler internals).
	purePkgs := []string{
		mod + "/cktype",
		mod + "/internal/bufpool",
		mod + "/internal/sqllex",
		mod + "/internal/chtype",
		mod + "/internal/ast",
		mod + "/expr",
		mod + "/schema",
		mod + "/query",
		mod + "/cksql",
		mod + "/ckadmin",
	}
	forbiddenPureDeps := []string{
		"net", "net/http", "crypto/tls", "crypto/x509",
		"database/sql", "database/sql/driver", "log/slog",
		mod, mod + "/ckexec", mod + "/ckexec/ckotel",
		mod + "/ckexec/native", mod + "/ckexec/ckhttp", mod + "/ckexec/stdsql",
		mod + "/internal/pool", mod + "/internal/tcp", mod + "/internal/httpch",
	}
	for _, pkg := range purePkgs {
		meta := metaByPkg[pkg]
		for _, bad := range forbiddenPureDeps {
			if meta.deps[bad] {
				t.Fatalf("DAG VIOLATION: %s transitively imports forbidden package %q", pkg, bad)
			}
		}
		if meta.imports["unsafe"] {
			t.Fatalf("DAG VIOLATION: %s directly imports unsafe", pkg)
		}
	}
	if metaByPkg[mod+"/cksql"].imports["reflect"] {
		t.Fatal("DAG VIOLATION: cksql must not import reflect")
	}

	// Layer 4 ckexec and ckexec/ckotel must not import transport packages or database/sql.
	for _, pkg := range []string{mod + "/ckexec", mod + "/ckexec/ckotel"} {
		meta := metaByPkg[pkg]
		for _, bad := range []string{"net", "net/http", "crypto/tls", "crypto/x509"} {
			if meta.deps[bad] {
				t.Fatalf("DAG VIOLATION: %s must not import transport package %q", pkg, bad)
			}
		}
	}
	if metaByPkg[mod+"/ckexec/native"].deps["net/http"] || metaByPkg[mod+"/ckexec/native"].deps[mod+"/internal/httpch"] {
		t.Fatal("DAG VIOLATION: ckexec/native must not depend on HTTP transport")
	}
	if metaByPkg[mod+"/ckexec/ckhttp"].deps[mod+"/internal/tcp"] {
		t.Fatal("DAG VIOLATION: ckexec/ckhttp must not depend on native TCP internals")
	}

	// Allowed repo-internal direct imports enforce strict unidirectional DAG ordering.
	allowedRepoImports := map[string]map[string]bool{
		mod:                     {},
		mod + "/cktype":         {},
		mod + "/internal/sqllex": {},
		mod + "/internal/bufpool": {
			mod + "/internal/wire": true,
		},
		mod + "/internal/chtype": {
			mod + "/cktype":          true,
			mod + "/internal/sqllex": true,
			mod + "/internal/wire":   true,
		},
		mod + "/internal/ast": {
			mod + "/cktype":          true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/expr": {
			mod + "/cktype":          true,
			mod + "/internal/ast":    true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/schema": {
			mod + "/cktype":          true,
			mod + "/expr":            true,
			mod + "/internal/ast":    true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/query": {
			mod + "/cktype":          true,
			mod + "/expr":            true,
			mod + "/schema":          true,
			mod + "/internal/ast":    true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/cksql": {
			mod + "/cktype":          true,
			mod + "/expr":            true,
			mod + "/query":           true,
			mod + "/internal/ast":    true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/ckadmin": {
			mod + "/expr":            true,
			mod + "/schema":          true,
			mod + "/query":           true,
			mod + "/internal/ast":    true,
			mod + "/internal/chtype": true,
			mod + "/internal/sqllex": true,
		},
		mod + "/ckexec": {
			mod + "/cktype":            true,
			mod + "/expr":              true,
			mod + "/schema":            true,
			mod + "/query":             true,
			mod + "/ckadmin":           true,
			mod + "/internal/ast":      true,
			mod + "/internal/chtype":   true,
			mod + "/internal/errcodes": true,
			mod + "/internal/sqllex":   true,
		},
		mod + "/ckexec/ckotel": {
			mod + "/ckexec": true,
		},
		mod + "/ckexec/native": {
			mod + "/query":                  true,
			mod + "/ckexec":                 true,
			mod + "/ckexec/internal/nbconv": true,
			mod + "/ckexec/internal/tlsutil": true,
			mod + "/internal/chframe":       true,
			mod + "/internal/chtype":        true,
			mod + "/internal/errcodes":      true,
			mod + "/internal/nativeblock":   true,
			mod + "/internal/pool":          true,
			mod + "/internal/sqllex":        true,
			mod + "/internal/tcp":           true,
			mod + "/internal/wire":          true,
		},
		mod + "/ckexec/ckhttp": {
			mod + "/query":                   true,
			mod + "/ckadmin":                 true,
			mod + "/ckexec":                  true,
			mod + "/ckexec/internal/nbconv":  true,
			mod + "/ckexec/internal/sqlscan": true,
			mod + "/ckexec/internal/tlsutil": true,
			mod + "/internal/chframe":        true,
			mod + "/internal/chtype":         true,
			mod + "/internal/httpch":         true,
			mod + "/internal/nativeblock":    true,
			mod + "/internal/sqllex":         true,
		},
		mod + "/ckexec/stdsql": {
			mod + "/cktype":                  true,
			mod + "/query":                   true,
			mod + "/ckadmin":                 true,
			mod + "/ckexec":                  true,
			mod + "/ckexec/internal/sqlscan": true,
			mod + "/internal/chtype":         true,
			mod + "/internal/sqllex":         true,
		},
	}
	for _, pkg := range allPkgs {
		allowed := allowedRepoImports[pkg]
		for imp := range metaByPkg[pkg].imports {
			if strings.HasPrefix(imp, mod) && !allowed[imp] {
				t.Fatalf("DAG VIOLATION: %s imports disallowed repo package %s", pkg, imp)
			}
		}
	}

	// Verify purego mode drops unsafe completely from ckexec.
	pureExec, err := runGo(t, "", "list", "-tags=purego", "-f", `{{join .Imports ","}}`, mod+"/ckexec")
	if err != nil {
		t.Fatalf("go list -tags=purego ckexec: %v\n%s", err, pureExec)
	}
	if splitCSVSet(strings.TrimSpace(pureExec))["unsafe"] {
		t.Fatal("PUREGO VIOLATION: ckexec under -tags=purego must not import unsafe")
	}
}

func TestExportedAPISnapshotAndBudgets(t *testing.T) {
	type pkgBudget struct {
		dir    string
		budget int
	}
	publicPackages := []pkgBudget{
		{".", 1},
		{"cktype", 510},
		{"expr", 315},
		{"schema", 210},
		{"query", 195},
		{"cksql", 20},
		{"ckadmin", 58},
		{"ckexec", 230},
		{"ckexec/ckotel", 65},
		{"ckexec/native", 65},
		{"ckexec/ckhttp", 105},
		{"ckexec/stdsql", 90},
	}

	var got []string
	totalSymbols := 0
	for _, pb := range publicPackages {
		syms, counts := collectExportedAPI(t, pb.dir)
		pkgTotal := len(syms)
		totalSymbols += pkgTotal
		t.Logf("API %-15s types=%3d funcs=%3d methods=%3d consts/vars=%3d TOTAL=%3d (budget<=%d)",
			pb.dir, counts.types, counts.funcs, counts.methods, counts.constsVars, pkgTotal, pb.budget)
		if pkgTotal > pb.budget {
			t.Errorf("package %q exported symbol count %d exceeds budget %d", pb.dir, pkgTotal, pb.budget)
		}
		prefix := "ckom"
		if pb.dir != "." {
			prefix = pb.dir
		}
		for _, sym := range syms {
			got = append(got, prefix+": "+sym)
		}
	}
	t.Logf("API PUBLIC TOTAL = %d symbols across %d packages", totalSymbols, len(publicPackages))
	slices.Sort(got)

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
		t.Fatalf("exported API changed (%d symbols, was %d):\n%s\n\nIf intended, run:\n\tGOWORK=off go test -run TestExportedAPISnapshotAndBudgets -update-api .\nand commit %s.",
			len(got), len(want), strings.Join(diff, "\n"), exportedAPIFile)
	}
}

type apiCounts struct {
	types      int
	funcs      int
	methods    int
	constsVars int
}

func collectExportedAPI(t *testing.T, dir string) ([]string, apiCounts) {
	t.Helper()
	ctx := build.Default
	ctx.CgoEnabled = false
	bp, err := ctx.ImportDir(dir, 0)
	if err != nil {
		t.Fatalf("import dir %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]struct{})
	var syms []string
	var counts apiCounts

	addSym := func(kind, sym string) {
		if _, dup := seen[sym]; dup {
			return
		}
		seen[sym] = struct{}{}
		syms = append(syms, sym)
		switch kind {
		case "type":
			counts.types++
		case "func":
			counts.funcs++
		case "method":
			counts.methods++
		case "val":
			counts.constsVars++
		}
	}

	for _, name := range bp.GoFiles {
		path := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil {
					addSym("func", "func "+d.Name.Name)
				} else {
					addSym("method", "method "+receiverName(d.Recv.List[0].Type)+"."+d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							addSym("type", "type "+s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, ident := range s.Names {
							if ident.IsExported() {
								addSym("val", strings.ToLower(d.Tok.String())+" "+ident.Name)
							}
						}
					}
				}
			}
		}
	}
	slices.Sort(syms)
	return syms, counts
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

func splitCSVSet(s string) map[string]bool {
	out := make(map[string]bool)
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out[item] = true
		}
	}
	return out
}

func runGo(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}
