package main

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
)

const (
	modulePath = "github.com/ecospec/go-ckom"
	schemaPath = modulePath + "/schema"
	cktypePath = modulePath + "/cktype"
	queryPath  = modulePath + "/query"
	ckexecPath = modulePath + "/ckexec"
)

type listedPackage struct {
	Dir, ImportPath, Export                  string
	GoFiles, CompiledGoFiles, InvalidGoFiles []string
	ImportMap                                map[string]string
	Module                                   *struct{ GoVersion string }
}

type loadedPackage struct {
	pkg         *types.Package
	fset        *token.FileSet
	files       []*ast.File
	info        *types.Info
	source      map[string][]byte
	importPaths map[string]string
}

func goList(dir, tags string, flags, patterns []string) ([]listedPackage, error) {
	args := append([]string{"list", "-json", "-compiled"}, flags...)
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	args = append(append(args, "--"), patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list in %s: %w\n%s", dir, err, stderr.String())
	}
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	var packages []listedPackage
	for {
		var p listedPackage
		err := json.UnmarshalDecode(dec, &p)
		if errors.Is(err, io.EOF) {
			return packages, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		packages = append(packages, p)
	}
}

type mappedImporter struct {
	types.ImporterFrom
	paths map[string]string
}

func (imp mappedImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if mapped, ok := imp.paths[path]; ok {
		path = mapped
	}
	return imp.ImporterFrom.ImportFrom(path, dir, mode)
}

func load(dir, out, tags string) (*loadedPackage, error) {
	flags := []string{"-export", "-deps"}
	packages, compileErr := goList(dir, tags, flags, []string{"."})
	if compileErr != nil {
		var err error
		packages, err = goList(dir, tags, []string{"-e"}, []string{"."})
		if err != nil {
			return nil, errors.Join(compileErr, err)
		}
	}
	if len(packages) == 0 {
		return nil, fmt.Errorf("go list returned no package in %s", dir)
	}
	target := packages[len(packages)-1]
	p := &loadedPackage{
		fset:        token.NewFileSet(),
		source:      make(map[string][]byte),
		importPaths: make(map[string]string),

		info: &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
			Scopes:     make(map[ast.Node]*types.Scope),
			Instances:  make(map[*ast.Ident]types.Instance),
		},
	}
	for _, path := range slices.Sorted(maps.Keys(target.ImportMap)) {
		p.importPaths[target.ImportMap[path]] = path
	}
	imports := make(map[string]bool)
	skippedGenerated := false
	names := target.CompiledGoFiles
	if len(names) == 0 {
		names = target.GoFiles
	}
	for _, name := range target.InvalidGoFiles {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if !filepath.IsAbs(name) {
			name = filepath.Join(target.Dir, name)
		}
		if filepath.Clean(name) == out {
			skippedGenerated = true
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if generated(data) {
			skippedGenerated = true
			continue
		}
		file, err := parser.ParseFile(p.fset, name, data, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		p.source[name] = data
		p.files = append(p.files, file)
		for _, spec := range file.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			imports[path] = true
		}
	}
	if len(p.files) == 0 {
		return nil, fmt.Errorf("no schema.Table declarations found in %s (no schema source files)", dir)
	}
	if compileErr != nil && len(imports) != 0 {
		var err error
		packages, err = goList(dir, tags, flags, slices.Sorted(maps.Keys(imports)))
		if err != nil {
			return nil, err
		}
	}
	exports := make(map[string]string)
	for _, item := range packages {
		if item.Export != "" {
			exports[item.ImportPath] = item.Export
		}
	}
	lookup := func(path string) (io.ReadCloser, error) {
		if file := exports[path]; file != "" {
			return os.Open(file)
		}
		return nil, fmt.Errorf("go list found no export archive for %q", path)
	}
	conf := types.Config{
		Importer: mappedImporter{importer.ForCompiler(p.fset, "gc", lookup).(types.ImporterFrom), target.ImportMap},
		Sizes:    types.SizesFor("gc", cmp.Or(os.Getenv("GOARCH"), runtime.GOARCH)),
	}
	if target.Module != nil && target.Module.GoVersion != "" {
		conf.GoVersion = "go" + target.Module.GoVersion
	}
	pkg, err := conf.Check(target.ImportPath, p.fset, p.files, p.info)
	if err != nil {
		return nil, fmt.Errorf("type check %s: %w", target.ImportPath, err)
	}
	if compileErr != nil && !skippedGenerated {
		return nil, compileErr
	}
	p.pkg = pkg
	return p, nil
}

func generated(data []byte) bool {
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.Equal(line, []byte(generatedHeader)) {
			return true
		}
	}
	return false
}
