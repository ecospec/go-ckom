package ckexec_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLayer4DependencyIsolation(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	modRoot := filepath.Dir(cwd)

	noSQLPkgs := []string{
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
	}
	for _, pkg := range noSQLPkgs {
		cmd := exec.Command("go", "list", "-deps", pkg)
		cmd.Dir = modRoot
		cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			dep = strings.TrimSpace(dep)
			if dep == "database/sql" || dep == "database/sql/driver" {
				t.Fatalf("ISOLATION VIOLATION: %s imports %s (only ckexec/stdsql may)", pkg, dep)
			}
			if (pkg == "github.com/ecospec/go-ckom/ckexec" || pkg == "github.com/ecospec/go-ckom/ckexec/ckotel") &&
				(dep == "net" || dep == "net/http" || dep == "crypto/tls") {
				t.Fatalf("ISOLATION VIOLATION: %s must not import transport package %s", pkg, dep)
			}
		}
	}

	// Verify ckexec under -tags=purego directly imports ZERO unsafe.
	cmdPure := exec.Command("go", "list", "-tags=purego", "-f", "{{range .Imports}}{{.}}\n{{end}}", "github.com/ecospec/go-ckom/ckexec")
	cmdPure.Dir = modRoot
	cmdPure.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	pureOut, err := cmdPure.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -tags=purego ckexec: %v\n%s", err, pureOut)
	}
	for _, imp := range strings.Split(strings.TrimSpace(string(pureOut)), "\n") {
		if strings.TrimSpace(imp) == "unsafe" {
			t.Fatal("PUREGO VIOLATION: ckexec under -tags=purego directly imports unsafe")
		}
	}
}
