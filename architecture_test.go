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
	"unsafe"

	internalast "github.com/ecospec/go-ckom/internal/ast"
)

var updateAPI = flag.Bool("update-api", false, "rewrite testdata/exported_api.txt from the current source")

const (
	exportedAPIFile = "testdata/exported_api.txt"
	modPath         = "github.com/ecospec/go-ckom"
)

func TestCoreLayersZeroExternalDeps(t *testing.T) {
	if out, err := runGo(t, "list", "-f", `{{join .Imports "\n"}}`, "."); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("root package must have zero imports: out=%q err=%v", out, err)
	}
	corePkgs := []string{
		modPath, modPath + "/cktype", modPath + "/internal/sqllex", modPath + "/internal/chtype",
		modPath + "/internal/ast", modPath + "/internal/errcodes", modPath + "/expr", modPath + "/schema",
		modPath + "/query", modPath + "/cksql", modPath + "/ckadmin", modPath + "/ckexec",
		modPath + "/ckexec/internal/drvutil", modPath + "/ckexec/stdsql",
	}
	out, err := runGo(t, append([]string{"list", "-f", `{{.ImportPath}}|{{join .Deps ","}}`}, corePkgs...)...)
	if err != nil {
		t.Fatalf("go list core deps: %v\n%s", err, out)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		pkg, deps, _ := strings.Cut(line, "|")
		for dep := range splitCSV(deps) {
			if first, _, _ := strings.Cut(dep, "/"); !strings.HasPrefix(dep, modPath) && strings.Contains(first, ".") {
				t.Fatalf("CORE ISOLATION VIOLATION: %s imports external %q", pkg, dep)
			}
		}
	}
	for _, dead := range []string{"fn", "sqlcompat", "otel", "cmd", "ckexec/native", "ckexec/ckhttp", "internal/tcp", "internal/httpch", "internal/wire", "contrib/clickhousev2", "contrib/chgo"} {
		if _, err := os.Stat(dead); !os.IsNotExist(err) {
			t.Fatalf("obsolete directory %q still exists", dead)
		}
	}
}

func TestStrictUnidirectionalDAG(t *testing.T) {
	allowed := map[string][]string{
		modPath: nil, modPath + "/cktype": nil, modPath + "/internal/sqllex": nil, modPath + "/internal/errcodes": nil,
		modPath + "/internal/chtype":         {"/cktype", "/internal/sqllex"},
		modPath + "/internal/ast":            {"/cktype", "/internal/chtype", "/internal/sqllex"},
		modPath + "/expr":                    {"/cktype", "/internal/ast", "/internal/chtype", "/internal/sqllex"},
		modPath + "/schema":                  {"/cktype", "/expr", "/internal/ast", "/internal/chtype", "/internal/sqllex"},
		modPath + "/query":                   {"/cktype", "/expr", "/schema", "/internal/ast", "/internal/chtype", "/internal/sqllex"},
		modPath + "/cksql":                   {"/cktype", "/expr", "/query", "/internal/ast", "/internal/chtype", "/internal/sqllex"},
		modPath + "/ckadmin":                 {"/expr", "/schema", "/query", "/internal/ast", "/internal/chtype", "/internal/sqllex"},
		modPath + "/ckexec":                  {"/cktype", "/expr", "/schema", "/query", "/ckadmin", "/internal/ast", "/internal/chtype", "/internal/errcodes", "/internal/sqllex"},
		modPath + "/ckexec/internal/drvutil": {"/cktype", "/query", "/ckexec", "/internal/errcodes", "/internal/sqllex"},
		modPath + "/ckexec/clickhousev2":     {"/cktype", "/query", "/ckexec", "/ckexec/internal/drvutil", "/internal/errcodes", "/internal/sqllex"},
		modPath + "/ckexec/chgo":             {"/cktype", "/query", "/ckexec", "/ckexec/internal/drvutil", "/internal/errcodes", "/internal/sqllex"},
		modPath + "/ckexec/stdsql":           {"/cktype", "/query", "/ckadmin", "/ckexec", "/internal/chtype", "/internal/sqllex"},
	}
	var allPkgs []string
	for p := range allowed {
		allPkgs = append(allPkgs, p)
	}
	out, err := runGo(t, append([]string{"list", "-f", `{{.ImportPath}}|{{join .Imports ","}}|{{join .Deps ","}}`}, allPkgs...)...)
	if err != nil {
		t.Fatalf("go list DAG: %v\n%s", err, out)
	}
	type meta struct{ imports, deps map[string]bool }
	byPkg := make(map[string]meta, len(allPkgs))
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		p := strings.SplitN(line, "|", 3)
		byPkg[p[0]] = meta{splitCSV(p[1]), splitCSV(p[2])}
	}
	pureBad := []string{"net", "net/http", "crypto/tls", "crypto/x509", "database/sql", "database/sql/driver", "log/slog", modPath, modPath + "/ckexec", "github.com/ClickHouse/clickhouse-go/v2", "github.com/ClickHouse/ch-go"}
	for pkg, allowSuffixes := range allowed {
		m := byPkg[pkg]
		if pkg != modPath+"/ckexec/stdsql" && pkg != modPath+"/ckexec/clickhousev2" && pkg != modPath+"/ckexec/chgo" && (m.deps["database/sql"] || m.deps["database/sql/driver"]) {
			t.Fatalf("DAG VIOLATION: %s imports database/sql", pkg)
		}
		if !strings.HasPrefix(pkg, modPath+"/ckexec") && pkg != modPath {
			for _, bad := range pureBad {
				if m.deps[bad] {
					t.Fatalf("DAG VIOLATION: %s imports forbidden %q", pkg, bad)
				}
			}
			if m.imports["unsafe"] {
				t.Fatalf("DAG VIOLATION: %s imports unsafe", pkg)
			}
		}
		for imp := range m.imports {
			if strings.HasPrefix(imp, modPath) && !slices.Contains(allowSuffixes, strings.TrimPrefix(imp, modPath)) {
				t.Fatalf("DAG VIOLATION: %s imports disallowed %s", pkg, imp)
			}
		}
	}
	if byPkg[modPath+"/cksql"].imports["reflect"] || byPkg[modPath+"/ckexec"].deps["net"] || byPkg[modPath+"/ckexec/chgo"].deps["github.com/ClickHouse/clickhouse-go/v2"] {
		t.Fatal("DAG VIOLATION: reflect/net/driver isolation broken")
	}
	if pureExec, err := runGo(t, "list", "-tags=purego", "-f", `{{join .Imports ","}}`, modPath+"/ckexec"); err != nil || splitCSV(strings.TrimSpace(pureExec))["unsafe"] {
		t.Fatalf("PUREGO VIOLATION: %q err=%v", pureExec, err)
	}
	if sz := unsafe.Sizeof(internalast.Node{}); sz != 64 {
		t.Fatalf("ast.Node size = %d, want 64", sz)
	}
}

func TestExportedAPISnapshotAndBudgets(t *testing.T) {
	pkgs := []struct {
		dir    string
		budget int
	}{
		{".", 1}, {"cktype", 200}, {"expr", 150}, {"schema", 160}, {"query", 110}, {"cksql", 12},
		{"ckadmin", 45}, {"ckexec", 170}, {"ckexec/clickhousev2", 25}, {"ckexec/chgo", 25}, {"ckexec/stdsql", 15},
	}
	var got []string
	for _, pb := range pkgs {
		syms := collectExportedAPI(t, pb.dir)
		if len(syms) > pb.budget {
			t.Errorf("package %q exported %d symbols > budget %d", pb.dir, len(syms), pb.budget)
		}
		pre := pb.dir
		if pre == "." {
			pre = "ckom"
		}
		for _, s := range syms {
			got = append(got, pre+": "+s)
		}
	}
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
	if !slices.Equal(got, want) {
		t.Fatalf("exported API changed (%d vs %d); run: GOWORK=off go test -run TestExportedAPISnapshotAndBudgets -update-api .", len(got), len(want))
	}
}

func collectExportedAPI(t *testing.T, dir string) []string {
	t.Helper()
	ctx := build.Default
	ctx.CgoEnabled = false
	bp, err := ctx.ImportDir(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	fset, seen, syms := token.NewFileSet(), map[string]bool{}, []string{}
	add := func(sym string) {
		if !seen[sym] {
			seen[sym] = true
			syms = append(syms, sym)
		}
	}
	for _, name := range bp.GoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil {
					add("func " + d.Name.Name)
				} else if r := recvName(d.Recv.List[0].Type); ast.IsExported(r) {
					add("method " + r + "." + d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							add("type " + s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.IsExported() {
								add(strings.ToLower(d.Tok.String()) + " " + id.Name)
							}
						}
					}
				}
			}
		}
	}
	slices.Sort(syms)
	return syms
}

func recvName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return recvName(x.X)
	case *ast.IndexExpr:
		return recvName(x.X)
	case *ast.IndexListExpr:
		return recvName(x.X)
	case *ast.Ident:
		return x.Name
	}
	return ""
}
func splitCSV(s string) map[string]bool {
	out := map[string]bool{}
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out[item] = true
		}
	}
	return out
}
func runGo(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}
