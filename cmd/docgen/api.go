package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type packageSpec struct {
	layer      string
	dir        string
	importPath string
}

const rootModulePath = "github.com/ecospec/go-ckom"

var v2PackageSpecs = []packageSpec{
	{layer: "Root Anchor", dir: ".", importPath: rootModulePath},
	{layer: "Layer 1 — Value Types", dir: "cktype", importPath: rootModulePath + "/cktype"},
	{layer: "Layer 2 — Expressions & Schema", dir: "expr", importPath: rootModulePath + "/expr"},
	{layer: "Layer 2 — Expressions & Schema", dir: "schema", importPath: rootModulePath + "/schema"},
	{layer: "Layer 3 — SQL Builder, Raw Templates & Admin", dir: "query", importPath: rootModulePath + "/query"},
	{layer: "Layer 3 — SQL Builder, Raw Templates & Admin", dir: "cksql", importPath: rootModulePath + "/cksql"},
	{layer: "Layer 3 — SQL Builder, Raw Templates & Admin", dir: "ckadmin", importPath: rootModulePath + "/ckadmin"},
	{layer: "Layer 4 — Execution, Transports & Telemetry", dir: "ckexec", importPath: rootModulePath + "/ckexec"},
	{layer: "Layer 4 — Execution, Transports & Telemetry", dir: "ckexec/ckotel", importPath: rootModulePath + "/ckexec/ckotel"},
	{layer: "Layer 4 — Execution, Transports & Telemetry", dir: "ckexec/native", importPath: rootModulePath + "/ckexec/native"},
	{layer: "Layer 4 — Execution, Transports & Telemetry", dir: "ckexec/ckhttp", importPath: rootModulePath + "/ckexec/ckhttp"},
	{layer: "Layer 4 — Execution, Transports & Telemetry", dir: "ckexec/stdsql", importPath: rootModulePath + "/ckexec/stdsql"},
	{layer: "Contrib Submodules", dir: "contrib/otel", importPath: rootModulePath + "/contrib/otel"},
	{layer: "Contrib Submodules", dir: "contrib/clickhousev2", importPath: rootModulePath + "/contrib/clickhousev2"},
	{layer: "Contrib Submodules", dir: "contrib/chgo", importPath: rootModulePath + "/contrib/chgo"},
}

type PackageAPI struct {
	Layer          string
	Dir            string
	ImportPath     string
	PackageName    string
	Summary        string
	Consts         []string
	Vars           []string
	Funcs          []FuncAPI
	Types          []TypeAPI
	GenericMethods []GenericMethodAPI
}

type TypeAPI struct {
	Name      string
	Signature string
	Summary   string
	Methods   []FuncAPI
}

type FuncAPI struct {
	Name      string
	Receiver  string
	Generic   bool
	Signature string
	Summary   string
}

type GenericMethodAPI struct {
	Dir        string
	ImportPath string
	Receiver   string
	Name       string
	Signature  string
	Summary    string
}

func extractAPI(root string) ([]PackageAPI, error) {
	ctx := build.Default
	ctx.CgoEnabled = false
	ctx.BuildTags = nil

	var out []PackageAPI
	for _, spec := range v2PackageSpecs {
		dirPath := filepath.Join(root, filepath.FromSlash(spec.dir))
		info, err := os.Stat(dirPath)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
			continue
		}
		if err != nil {
			return nil, err
		}
		bp, err := ctx.ImportDir(dirPath, 0)
		if err != nil {
			if _, ok := errors.AsType[*build.NoGoError](err); ok {
				continue
			}
			return nil, fmt.Errorf("inspect %s: %w", spec.dir, err)
		}
		if len(bp.GoFiles) == 0 {
			continue
		}
		pkg, err := parsePackageAPI(spec, dirPath, bp.GoFiles)
		if err != nil {
			return nil, err
		}
		out = append(out, pkg)
	}
	return out, nil
}

func parsePackageAPI(spec packageSpec, dirPath string, goFiles []string) (PackageAPI, error) {
	fset := token.NewFileSet()
	pkg := PackageAPI{
		Layer:      spec.layer,
		Dir:        spec.dir,
		ImportPath: spec.importPath,
	}

	typesByName := make(map[string]*TypeAPI)
	seenFuncs := make(map[string]bool)
	seenMethods := make(map[string]bool)
	seenConsts := make(map[string]bool)
	seenVars := make(map[string]bool)

	sortedFiles := slices.Clone(goFiles)
	slices.Sort(sortedFiles)

	for _, fileName := range sortedFiles {
		filePath := filepath.Join(dirPath, fileName)
		file, err := parser.ParseFile(fset, filePath, nil, parser.ParseComments)
		if err != nil {
			return PackageAPI{}, fmt.Errorf("parse %s: %w", filePath, err)
		}
		if pkg.PackageName == "" {
			pkg.PackageName = file.Name.Name
		}
		if pkg.Summary == "" && file.Doc != nil {
			pkg.Summary = firstDocSentence(file.Doc.Text())
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if err := collectGenDecl(fset, d, &pkg, typesByName, seenConsts, seenVars); err != nil {
					return PackageAPI{}, fmt.Errorf("%s: %w", filePath, err)
				}
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if err := collectFuncDecl(fset, d, &pkg, typesByName, seenFuncs, seenMethods); err != nil {
					return PackageAPI{}, fmt.Errorf("%s: %w", filePath, err)
				}
			}
		}
	}

	slices.Sort(pkg.Consts)
	slices.Sort(pkg.Vars)
	slices.SortFunc(pkg.Funcs, func(a, b FuncAPI) int {
		return cmp.Compare(a.Name, b.Name)
	})
	pkg.Types = make([]TypeAPI, 0, len(typesByName))
	for _, t := range typesByName {
		if t.Signature == "" {
			// Skip methods attached to unexported types.
			continue
		}
		slices.SortFunc(t.Methods, func(a, b FuncAPI) int {
			return cmp.Compare(a.Name, b.Name)
		})
		pkg.Types = append(pkg.Types, *t)
	}
	slices.SortFunc(pkg.Types, func(a, b TypeAPI) int {
		return cmp.Compare(a.Name, b.Name)
	})
	slices.SortFunc(pkg.GenericMethods, func(a, b GenericMethodAPI) int {
		if c := cmp.Compare(a.Receiver, b.Receiver); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return pkg, nil
}

func collectGenDecl(
	fset *token.FileSet,
	d *ast.GenDecl,
	pkg *PackageAPI,
	typesByName map[string]*TypeAPI,
	seenConsts, seenVars map[string]bool,
) error {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if !s.Name.IsExported() {
				continue
			}
			sig, err := formatTypeHeader(fset, s)
			if err != nil {
				return err
			}
			docText := ""
			if s.Doc != nil {
				docText = s.Doc.Text()
			} else if d.Doc != nil && len(d.Specs) == 1 {
				docText = d.Doc.Text()
			}
			entry := typesByName[s.Name.Name]
			if entry == nil {
				entry = &TypeAPI{Name: s.Name.Name}
				typesByName[s.Name.Name] = entry
			}
			entry.Signature = sig
			entry.Summary = firstDocSentence(docText)
		case *ast.ValueSpec:
			for _, ident := range s.Names {
				if !ident.IsExported() {
					continue
				}
				switch d.Tok {
				case token.CONST:
					if !seenConsts[ident.Name] {
						seenConsts[ident.Name] = true
						pkg.Consts = append(pkg.Consts, ident.Name)
					}
				case token.VAR:
					if !seenVars[ident.Name] {
						seenVars[ident.Name] = true
						pkg.Vars = append(pkg.Vars, ident.Name)
					}
				}
			}
		}
	}
	return nil
}

func collectFuncDecl(
	fset *token.FileSet,
	d *ast.FuncDecl,
	pkg *PackageAPI,
	typesByName map[string]*TypeAPI,
	seenFuncs, seenMethods map[string]bool,
) error {
	sig, err := formatFuncSignature(fset, d)
	if err != nil {
		return err
	}
	summary := ""
	if d.Doc != nil {
		summary = firstDocSentence(d.Doc.Text())
	}
	if d.Recv == nil || len(d.Recv.List) == 0 {
		if seenFuncs[d.Name.Name] {
			return nil
		}
		seenFuncs[d.Name.Name] = true
		pkg.Funcs = append(pkg.Funcs, FuncAPI{
			Name:      d.Name.Name,
			Generic:   d.Type != nil && d.Type.TypeParams != nil && len(d.Type.TypeParams.List) > 0,
			Signature: sig,
			Summary:   summary,
		})
		return nil
	}

	recvBase := receiverBaseName(d.Recv.List[0].Type)
	if recvBase == "" || !ast.IsExported(recvBase) {
		return nil
	}
	key := recvBase + "." + d.Name.Name
	if seenMethods[key] {
		return nil
	}
	seenMethods[key] = true

	isGenericMethod := d.Type != nil && d.Type.TypeParams != nil && len(d.Type.TypeParams.List) > 0
	recvDisplay, err := formatNodeString(fset, d.Recv.List[0].Type)
	if err != nil {
		return err
	}
	entry := typesByName[recvBase]
	if entry == nil {
		entry = &TypeAPI{Name: recvBase}
		typesByName[recvBase] = entry
	}
	entry.Methods = append(entry.Methods, FuncAPI{
		Name:      d.Name.Name,
		Receiver:  recvDisplay,
		Generic:   isGenericMethod,
		Signature: sig,
		Summary:   summary,
	})
	if isGenericMethod {
		pkg.GenericMethods = append(pkg.GenericMethods, GenericMethodAPI{
			Dir:        pkg.Dir,
			ImportPath: pkg.ImportPath,
			Receiver:   recvDisplay,
			Name:       d.Name.Name,
			Signature:  sig,
			Summary:    summary,
		})
	}
	return nil
}

func receiverBaseName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return receiverBaseName(x.X)
	case *ast.IndexExpr:
		return receiverBaseName(x.X)
	case *ast.IndexListExpr:
		return receiverBaseName(x.X)
	case *ast.Ident:
		return x.Name
	default:
		return ""
	}
}

func formatFuncSignature(fset *token.FileSet, d *ast.FuncDecl) (string, error) {
	clone := &ast.FuncDecl{
		Recv: d.Recv,
		Name: d.Name,
		Type: d.Type,
	}
	s, err := formatNodeString(fset, clone)
	if err != nil {
		return "", err
	}
	return collapseWhitespace(s), nil
}

func formatTypeHeader(fset *token.FileSet, s *ast.TypeSpec) (string, error) {
	var b strings.Builder
	b.WriteString("type ")
	b.WriteString(s.Name.Name)
	if s.TypeParams != nil && len(s.TypeParams.List) > 0 {
		tp, err := formatFieldListBrackets(fset, s.TypeParams)
		if err != nil {
			return "", err
		}
		b.WriteString(tp)
	}
	if s.Assign.IsValid() {
		rhs, err := formatNodeString(fset, s.Type)
		if err != nil {
			return "", err
		}
		b.WriteString(" = ")
		b.WriteString(collapseWhitespace(rhs))
		return b.String(), nil
	}
	switch t := s.Type.(type) {
	case *ast.StructType:
		b.WriteString(" struct")
	case *ast.InterfaceType:
		b.WriteString(" interface")
	default:
		rhs, err := formatNodeString(fset, t)
		if err != nil {
			return "", err
		}
		b.WriteByte(' ')
		b.WriteString(collapseWhitespace(rhs))
	}
	return b.String(), nil
}

func formatFieldListBrackets(fset *token.FileSet, fl *ast.FieldList) (string, error) {
	if fl == nil || len(fl.List) == 0 {
		return "", nil
	}
	parts := make([]string, 0, len(fl.List))
	for _, field := range fl.List {
		typ, err := formatNodeString(fset, field.Type)
		if err != nil {
			return "", err
		}
		typ = collapseWhitespace(typ)
		if len(field.Names) == 0 {
			parts = append(parts, typ)
			continue
		}
		names := make([]string, len(field.Names))
		for i, n := range field.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+typ)
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

func formatNodeString(fset *token.FileSet, node any) (string, error) {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func collapseWhitespace(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func firstDocSentence(doc string) string {
	doc = strings.TrimSpace(normalizeLF(doc))
	if doc == "" {
		return ""
	}
	para, _, _ := strings.Cut(doc, "\n\n")
	para = collapseWhitespace(para)
	if end := sentenceEnd.FindStringIndex(para); end != nil {
		return strings.TrimSpace(para[:end[1]])
	}
	return para
}

func renderAPI(pkgs []PackageAPI) string {
	var out strings.Builder
	out.WriteString(generated + "\n\n# go-ckom v2 Public API Reference\n\n")
	out.WriteString("Generated from the Go 1.27 source tree by `cmd/docgen`. Every concrete Go 1.27 generic method signature retains both its receiver and method type parameters verbatim.\n\n")

	out.WriteString("## Package Layers\n\n")
	out.WriteString("| Layer | Package | Types | Functions | Methods | Consts/Vars |\n")
	out.WriteString("| --- | --- | ---: | ---: | ---: | ---: |\n")
	var allGeneric []GenericMethodAPI
	for _, pkg := range pkgs {
		methodCount := 0
		for _, t := range pkg.Types {
			methodCount += len(t.Methods)
		}
		pkgTarget := rebaseTarget(pkg.Dir+"/", ".", "docs", nil)
		if pkg.Dir == "." {
			pkgTarget = "../"
		}
		fmt.Fprintf(&out, "| %s | [`%s`](%s) | %d | %d | %d | %d |\n",
			pkg.Layer, pkg.ImportPath, pkgTarget,
			len(pkg.Types), len(pkg.Funcs), methodCount, len(pkg.Consts)+len(pkg.Vars))
		allGeneric = append(allGeneric, pkg.GenericMethods...)
	}

	if len(allGeneric) > 0 {
		out.WriteString("\n## Go 1.27 Generic Methods\n\n")
		out.WriteString("These methods use Go 1.27 concrete generic method type parameters (compile-time type checked, zero `any` boxing):\n\n")
		out.WriteString("| Package | Signature |\n")
		out.WriteString("| --- | --- |\n")
		for _, gm := range allGeneric {
			fmt.Fprintf(&out, "| `%s` | `%s` |\n", gm.Dir, escapeTableCode(gm.Signature))
		}
	}

	for _, pkg := range pkgs {
		pkgTarget := rebaseTarget(pkg.Dir+"/", ".", "docs", nil)
		if pkg.Dir == "." {
			pkgTarget = "../"
		}
		fmt.Fprintf(&out, "\n## `%s`\n\n", pkg.ImportPath)
		fmt.Fprintf(&out, "Layer: %s · Source: [`%s`](%s)\n", pkg.Layer, path.Clean(pkg.Dir), pkgTarget)
		if pkg.Summary != "" {
			fmt.Fprintf(&out, "\n%s\n", pkg.Summary)
		}
		if len(pkg.Consts) > 0 {
			fmt.Fprintf(&out, "\n### Constants\n\n`%s`\n", strings.Join(pkg.Consts, "`, `"))
		}
		if len(pkg.Vars) > 0 {
			fmt.Fprintf(&out, "\n### Variables\n\n`%s`\n", strings.Join(pkg.Vars, "`, `"))
		}
		if len(pkg.Funcs) > 0 {
			out.WriteString("\n### Functions\n\n```text\n")
			for _, fn := range pkg.Funcs {
				out.WriteString(fn.Signature)
				out.WriteByte('\n')
			}
			out.WriteString("```\n")
		}
		if len(pkg.Types) > 0 {
			out.WriteString("\n### Types and Methods\n\n```text\n")
			for i, t := range pkg.Types {
				if i > 0 {
					out.WriteByte('\n')
				}
				out.WriteString(t.Signature)
				out.WriteByte('\n')
				for _, m := range t.Methods {
					out.WriteString("  ")
					out.WriteString(m.Signature)
					out.WriteByte('\n')
				}
			}
			out.WriteString("```\n")
		}
	}
	return out.String()
}

func escapeTableCode(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}
