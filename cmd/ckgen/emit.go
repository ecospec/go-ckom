package main

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"unicode"
)

var initialisms = strings.Fields("ACL API ASCII CPU CSS DNS EOF GUID HTML HTTP HTTPS ID IP IPv4 IPv6 JSON QPS RAM RPC SDK SLA SMTP SQL SSH TCP TLS TTL UDP UI UID URI URL UTF8 UUID VM XML XMPP XSRF XSS")

func pascal(name string) string {
	var words []string
	for _, chunk := range strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		runes := []rune(chunk)
		start := 0
		for i := 1; i < len(runes); i++ {
			prev, curr := runes[i-1], runes[i]
			if unicode.IsUpper(curr) && (!unicode.IsUpper(prev) || i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
				words = append(words, string(runes[start:i]))
				start = i
			}
		}
		words = append(words, string(runes[start:]))
	}
	var result strings.Builder
	for i := 0; i < len(words); i++ {
		word := words[i]
		if i+1 < len(words) {
			joined := word + words[i+1]
			if strings.EqualFold(joined, "IPv4") || strings.EqualFold(joined, "IPv6") {
				word = joined
				i++
			}
		}
		if idx := slices.IndexFunc(initialisms, func(s string) bool { return strings.EqualFold(s, word) }); idx >= 0 {
			result.WriteString(initialisms[idx])
			continue
		}
		rs := []rune(strings.ToLower(word))
		rs[0] = unicode.ToUpper(rs[0])
		if result.Len() == 0 && !unicode.IsUpper(rs[0]) {
			result.WriteByte('X')
		}
		result.WriteString(string(rs))
	}
	return result.String()
}

type emitter struct {
	*loadedPackage
	used    map[string]bool
	imports map[string]importName
}

type importName struct {
	name, declared string
}

func (e *emitter) name(base string) string {
	name := base
	for i := 2; e.used[name] || token.Lookup(name).IsKeyword() || types.Universe.Lookup(name) != nil; i++ {
		name = base + strconv.Itoa(i)
	}
	e.used[name] = true
	return name
}

func (e *emitter) qualify(path, base string) string {
	if path == e.pkg.Path() {
		return ""
	}
	path = cmp.Or(e.importPaths[path], path)
	imp, ok := e.imports[path]
	if !ok {
		imp = importName{e.name(base), base}
		e.imports[path] = imp
	}
	return imp.name + "."
}

func (e *emitter) typeString(t types.Type) string {
	return types.TypeString(t, func(pkg *types.Package) string {
		return strings.TrimSuffix(e.qualify(pkg.Path(), pkg.Name()), ".")
	})
}

// Render the original expression, qualifying free names and substituting
// the arguments and locals captured while inspecting a schema helper.
func (e *emitter) render(expr *expression) (string, error) {
	file := e.fset.File(expr.node.Pos())
	src := e.source[file.Name()]
	last := file.Offset(expr.node.Pos())
	var out strings.Builder
	var err error
	replace := func(node ast.Node, text string) {
		start := file.Offset(node.Pos())
		out.Write(src[last:start])
		out.WriteString(text)
		last = file.Offset(node.End())
	}
	selectorNames := make(map[*ast.Ident]bool)
	ast.Inspect(expr.node, func(node ast.Node) bool {
		if err != nil {
			return false
		}
		switch n := node.(type) {
		case *ast.SelectorExpr:
			selectorNames[n.Sel] = true
		case *ast.Ident:
			if selectorNames[n] {
				break
			}
			obj := e.info.Uses[n]
			param, specialized := expr.locals[obj].data.(types.Type)
			switch {
			case obj == nil || obj.Pkg() == nil:
			case obj.Parent() == obj.Pkg().Scope():
				replace(n, e.qualify(obj.Pkg().Path(), obj.Pkg().Name())+n.Name)
			case specialized:
				replace(n, e.typeString(param))
			case expr.locals[obj].code != nil:
				var sub string
				sub, err = e.render(expr.locals[obj].code)
				if err == nil {
					replace(n, "("+sub+")")
				}
			default:
				switch obj := obj.(type) {
				case *types.Var:
					if !obj.IsField() {
						err = fmt.Errorf("cannot reconstruct local variable %q", n.Name)
					}
				case *types.Const:
					text := obj.Val().ExactString()
					if basic, ok := obj.Type().(*types.Basic); !ok || basic.Info()&types.IsUntyped == 0 {
						text = e.typeString(obj.Type()) + "(" + text + ")"
					}
					replace(n, "("+text+")")
				case *types.PkgName:
					replace(n, strings.TrimSuffix(e.qualify(obj.Imported().Path(), obj.Imported().Name()), "."))
				case *types.TypeName:
					err = fmt.Errorf("cannot reconstruct local type %q", n.Name)
				}
			}
		}
		return true
	})
	if err != nil {
		return "", err
	}
	out.Write(src[last:file.Offset(expr.node.End())])
	return out.String(), nil
}

type emittedColumn struct {
	Name, Field, Type, InsertType, Tag, InsertTag, QuotedName, Source, Bind string
	Readable, Insertable, Default, Option, Required                         bool
}

type emittedTable struct {
	Prefix, Engine, Ref string
	Columns, Insertable []emittedColumn
}

func emit(p *loadedPackage, tables []table) ([]byte, error) {
	e := emitter{loadedPackage: p, used: make(map[string]bool), imports: make(map[string]importName)}
	for _, name := range p.pkg.Scope().Names() {
		e.used[name] = true
	}
	for _, t := range tables {
		for _, name := range []string{t.prefix + "SelectRow", t.prefix + "InsertRow", t.prefix + "BatchInserter", "New" + t.prefix + "BatchInserter", "New" + t.prefix + "BatchInserterFromBatch"} {
			e.used[name] = true
		}
	}
	locals := make(map[string]string)
	for _, name := range strings.Fields("ctx runner table cols b batch row rows cp err col included allowExcluded detail v ok") {
		locals[name] = e.name(name)
	}
	context := e.qualify("context", "context")
	ckom := e.qualify(ckomPath, "ckom")
	errs := e.qualify("errors", "errors")
	sync := e.qualify("sync", "sync")
	var body bytes.Buffer
	for _, t := range tables {
		output := emittedTable{Prefix: t.prefix, Engine: e.typeString(t.engine), Ref: t.ref}
		for _, c := range t.columns {
			col := emittedColumn{
				Name: c.name, Field: pascal(cmp.Or(c.key, c.name)), Type: e.typeString(c.typ), QuotedName: strconv.Quote(c.name),
				Readable: c.role != ephemeral, Insertable: c.role != computed, Default: c.role == writable && c.hasDefault,
				Option: instantiated(c.typ, cktypePath, "Option") != nil, Required: c.required,
			}
			col.InsertType = col.Type
			tag := "db:" + strconv.Quote(cmp.Or(c.key, c.name)) + " json:"
			col.Tag = strconv.Quote(tag + strconv.Quote(c.name))
			col.InsertTag = col.Tag
			if col.Default {
				col.InsertTag = strconv.Quote(tag + strconv.Quote(c.name+",omitzero"))
				if !col.Option {
					col.InsertType = e.qualify(cktypePath, "cktype") + "Option[" + col.Type + "]"
				}
			}
			if col.Insertable {
				col.Bind = ckom + "BindBatchColumn"
				col.Source = c.ref
				if c.role == ephemeral {
					col.Bind = ckom + "BindBatchEphemeralColumn"
				}
				if col.Source == "" {
					typ, err := e.render(c.datatype)
					if err != nil {
						return nil, fmt.Errorf("%s.%s: %w", t.prefix, col.Field, err)
					}
					col.Source = ckom + "Column(" + col.QuotedName + ", " + typ + ")"
					if c.role == ephemeral {
						col.Source += ".Ephemeral()"
					}
				}
				output.Insertable = append(output.Insertable, col)
			}
			output.Columns = append(output.Columns, col)
		}
		if err := tableTemplate.Execute(&body, struct {
			emittedTable
			Local                    map[string]string
			C, Context, Errors, Sync string
			Operations               []string
		}{output, locals, ckom, context, errs, sync, []string{"Flush", "Send", "Abort"}}); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "%s\n\npackage %s\n\nimport (\n", generatedHeader, p.pkg.Name())
	for _, path := range slices.Sorted(maps.Keys(e.imports)) {
		if imp := e.imports[path]; imp.name != imp.declared {
			fmt.Fprintf(&out, "%s ", imp.name)
		}
		fmt.Fprintf(&out, "%q\n", path)
	}
	out.WriteString(")\n")
	out.Write(body.Bytes())
	data, err := format.Source(out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format generated code: %w", err)
	}
	return data, nil
}

var tableTemplate = template.Must(template.New("table").Funcs(template.FuncMap{
	"tag": func(s string) string {
		txt, _ := strconv.Unquote(s)
		if strings.ContainsRune(txt, '`') {
			return s
		}
		return "`" + txt + "`"
	},
}).Parse(`
{{- $l := .Local -}}
{{- $c := .C -}}
{{- $e := .Errors -}}
{{- $t := .Prefix -}}
{{- $ctx := .Context -}}

type {{$t}}SelectRow struct {
	{{range .Columns}}{{if .Readable}}{{.Field}} {{.Type}} {{tag .Tag}}
	{{end}}{{end}}
}

type {{$t}}InsertRow struct {
	{{range .Insertable}}{{.Field}} {{.InsertType}} {{tag .InsertTag}}
	{{end}}
}

type {{$t}}BatchInserter struct {
	batch *{{$c}}TypedBatch
	mu {{.Sync}}Mutex
	{{range .Insertable}}column{{.Field}} {{$c}}BatchColumn[{{.Type}}]
	has{{.Field}} bool
	{{end}}
}

func New{{$t}}BatchInserter({{$l.ctx}} {{$ctx}}Context, {{$l.runner}} {{$c}}Runner, {{$l.table}} {{$c}}Table[{{.Engine}}], {{$l.cols}} ...{{$c}}WriteColumn) (*{{$t}}BatchInserter, error) {
	{{$l.batch}}, {{$l.err}} := {{$c}}NewTypedBatch({{$l.ctx}}, {{$l.runner}}, {{$l.table}}, {{$l.cols}}...)
	if {{$l.err}} != nil {
		return nil, {{$l.err}}
	}
	{{$l.b}} := &{{$t}}BatchInserter{batch: {{$l.batch}}}
	if {{$l.err}} := {{$l.b}}.bind({{$l.table}}, {{$l.cols}}, false); {{$l.err}} != nil {
		_ = {{$l.batch}}.Abort({{$l.ctx}})
		return nil, {{$l.err}}
	}
	return {{$l.b}}, nil
}

func New{{$t}}BatchInserterFromBatch({{$l.batch}} *{{$c}}TypedBatch) (*{{$t}}BatchInserter, error) {
	if {{$l.batch}} == nil {
		return nil, {{$e}}New("missing typed batch")
	}
	{{$l.b}} := &{{$t}}BatchInserter{batch: {{$l.batch}}}
	{{if .Ref -}}
	if {{$l.err}} := {{$l.b}}.bind({{.Ref}}, nil, true); {{$l.err}} != nil {
	{{else -}}
	// A standalone factory does not publish a table owner to check against.
	var {{$l.table}} {{$c}}Table[{{.Engine}}]
	if {{$l.err}} := {{$l.b}}.bind({{$l.table}}, nil, true); {{$l.err}} != nil {
	{{end -}}
		return nil, {{$l.err}}
	}
	return {{$l.b}}, nil
}

func ({{$l.b}} *{{$t}}BatchInserter) bind({{$l.table}} {{$c}}Table[{{.Engine}}], {{$l.cols}} []{{$c}}WriteColumn, {{$l.allowExcluded}} bool) error {
	{{if .Insertable -}}
	{{$l.included}} := make(map[string]bool, len({{$l.cols}}))
	for _, {{$l.col}} := range {{$l.cols}} {
		{{$l.included}}[{{$l.col}}.Name()] = true
	}
	{{range .Insertable -}}
	if len({{$l.cols}}) == 0 || {{$l.included}}[{{.QuotedName}}] {
		{{$l.col}} := {{.Source}}
		if {{$l.table}}.Name() != "" {
			{{$l.col}} = {{$c}}ColFrom({{$l.table}}, {{$l.col}})
		}
		{{$l.v}}, {{$l.err}} := {{.Bind}}({{$l.b}}.batch, {{$l.col}})
		{{if .Required -}}
		if {{$l.err}} != nil {
			return {{$l.err}}
		}
		{{$l.b}}.column{{.Field}}, {{$l.b}}.has{{.Field}} = {{$l.v}}, true
		{{else -}}
		if {{$l.err}} == nil {
			{{$l.b}}.column{{.Field}}, {{$l.b}}.has{{.Field}} = {{$l.v}}, true
		} else if {{$l.detail}}, {{$l.ok}} := {{$e}}AsType[*{{$c}}Error]({{$l.err}}); !{{$l.allowExcluded}} || !{{$l.ok}} || {{$l.detail}}.Kind != {{$c}}ErrorKindClientValidation || {{$l.detail}}.Message != "column was excluded from the batch" {
			return {{$l.err}}
		}
		{{end -}}
	}{{if .Required}} else {
		return {{$e}}New({{printf "required column %q is excluded from the batch" .Name | printf "%q"}})
	}{{end}}
	{{end -}}
	return nil
	{{else -}}
	return {{$e}}New("table has no insertable columns")
	{{end -}}
}

func ({{$l.b}} *{{$t}}BatchInserter) Batch() *{{$c}}TypedBatch {
	if {{$l.b}} == nil {
		return nil
	}
	return {{$l.b}}.batch
}

func ({{$l.b}} *{{$t}}BatchInserter) Append({{$l.row}} {{$t}}InsertRow) error {
	if {{$l.b}}.Batch() == nil {
		return {{$e}}New("missing typed batch")
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.appendRow({{$l.row}})
}

func ({{$l.b}} *{{$t}}BatchInserter) appendRow({{$l.row}} {{$t}}InsertRow) ({{$l.err}} error) {
	{{$l.cp}} := {{$l.b}}.batch.Checkpoint()
	defer func() {
		if {{$l.err}} != nil {
			_ = {{$l.b}}.batch.Rollback({{$l.cp}})
		}
	}()
	{{range .Insertable -}}
	if {{$l.b}}.has{{.Field}} {
		{{if and .Default (not .Option) -}}
		{{$l.v}}, {{$l.ok}} := {{$l.row}}.{{.Field}}.Get()
		if !{{$l.ok}} {
			if {{$l.row}}.{{.Field}}.IsNull() {
				return {{$e}}New({{printf "column %q: non-nullable column cannot be null" .Name | printf "%q"}})
			}
			return {{$e}}New({{printf "column %q is unset; Native blocks require a value for each selected column" .Name | printf "%q"}})
		}
		if {{$l.err}} := {{$l.b}}.column{{.Field}}.Append({{$l.v}}); {{$l.err}} != nil {
		{{else -}}
		if {{$l.err}} := {{$l.b}}.column{{.Field}}.Append({{$l.row}}.{{.Field}}); {{$l.err}} != nil {
		{{end -}}
			return {{$l.err}}
		}
	}{{if or .Default .Option}} else if !{{$l.row}}.{{.Field}}.IsUnset() {
		return {{$e}}New({{printf "column %q is excluded from the batch" .Name | printf "%q"}})
	}{{end}}
	{{end -}}
	return {{$l.b}}.batch.CommitRow({{$l.cp}})
}

func ({{$l.b}} *{{$t}}BatchInserter) AppendRows({{$l.rows}} []{{$t}}InsertRow) error {
	if {{$l.b}}.Batch() == nil {
		return {{$e}}New("missing typed batch")
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	{{$l.cp}} := {{$l.b}}.batch.Checkpoint()
	for _, {{$l.row}} := range {{$l.rows}} {
		if {{$l.err}} := {{$l.b}}.appendRow({{$l.row}}); {{$l.err}} != nil {
			_ = {{$l.b}}.batch.Rollback({{$l.cp}})
			return {{$l.err}}
		}
	}
	return nil
}

{{range .Operations -}}
func ({{$l.b}} *{{$t}}BatchInserter) {{.}}({{$l.ctx}} {{$ctx}}Context) error {
	if {{$l.b}}.Batch() == nil {
		return {{$e}}New("missing typed batch")
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.batch.{{.}}({{$l.ctx}})
}

{{end -}}
func ({{$l.b}} *{{$t}}BatchInserter) Rows() int {
	if {{$l.b}}.Batch() == nil {
		return 0
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.batch.Rows()
}
`))
