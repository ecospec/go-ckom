package main

import (
	"bytes"
	"cmp"
	"fmt"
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

type emittedColumn struct {
	Name          string
	Field         string
	Type          string
	InsertType    string
	NullableElem  string
	Tag           string
	InsertTag     string
	QuotedName    string
	ColRef        string
	Readable      bool
	Insertable    bool
	Default       bool
	Nullable      bool
	Option        bool
	NeedsValidate bool
}

type emittedTable struct {
	Prefix           string
	SelfType         string
	Ref              string
	Name             string
	QuotedName       string
	QuotedDB         string
	QuotedInsertCols string
	Columns          []emittedColumn
	Readable         []emittedColumn
	Insertable       []emittedColumn
	HasValidation    bool
}

func emit(p *loadedPackage, tables []table) ([]byte, error) {
	e := emitter{
		loadedPackage: p,
		used:          make(map[string]bool),
		imports:       make(map[string]importName),
	}
	for _, name := range p.pkg.Scope().Names() {
		e.used[name] = true
	}
	for _, t := range tables {
		for _, name := range generatedSymbolNames(t.prefix) {
			e.used[name] = true
		}
	}
	locals := make(map[string]string)
	for _, name := range strings.Fields("ctx bx table cols ib spec block ins b row rows err col included v ok") {
		locals[name] = e.name(name)
	}

	ctxPkg := e.qualify("context", "context")
	errPkg := e.qualify("errors", "errors")
	syncPkg := e.qualify("sync", "sync")
	ckexecPkg := e.qualify(ckexecPath, "ckexec")
	queryPkg := e.qualify(queryPath, "query")
	schemaPkg := e.qualify(schemaPath, "schema")

	needFallbackCol := false
	for _, t := range tables {
		for _, c := range t.columns {
			if !isComputedRole(c.role) && (t.ref == "" || c.structField == "") {
				needFallbackCol = true
			}
		}
	}
	var fallbackHolder, fallbackFunc, cktypePkg string
	if needFallbackCol {
		fallbackHolder = e.name("ckgenColHolder")
		fallbackFunc = e.name("ckgenInsertCol")
		cktypePkg = e.qualify(cktypePath, "cktype")
	}

	var body bytes.Buffer
	for _, t := range tables {
		output := emittedTable{
			Prefix:     t.prefix,
			SelfType:   e.typeString(t.selfType),
			Ref:        t.ref,
			Name:       t.name,
			QuotedName: strconv.Quote(t.name),
			QuotedDB:   strconv.Quote(t.database),
		}
		var insertQuoted []string
		for _, c := range t.columns {
			field := columnFieldName(c)
			colTypeStr := e.typeString(c.typ)
			nullableNamed := instantiated(c.typ, cktypePath, "Nullable")
			optionNamed := instantiated(c.typ, cktypePath, "Option")

			col := emittedColumn{
				Name:       c.name,
				Field:      field,
				Type:       colTypeStr,
				InsertType: colTypeStr,
				QuotedName: strconv.Quote(c.name),
				Readable:   c.role != roleEphemeral,
				Insertable: !isComputedRole(c.role),
				Default:    c.role == roleWritable && c.hasDefault,
				Nullable:   nullableNamed != nil,
				Option:     optionNamed != nil,
			}
			if nullableNamed != nil {
				col.NullableElem = e.typeString(nullableNamed.TypeArgs().At(0))
			}
			if t.ref != "" && c.structField != "" {
				col.ColRef = t.ref + "." + c.structField
			}

			baseTag := "ch:" + strconv.Quote(c.name) + " json:"
			col.Tag = strconv.Quote(baseTag + strconv.Quote(c.name))
			col.InsertTag = col.Tag
			if col.Default {
				col.InsertTag = strconv.Quote(baseTag + strconv.Quote(c.name+",omitzero"))
				if !col.Option {
					cktypePkg = e.qualify(cktypePath, "cktype")
					if col.Nullable {
						col.InsertType = cktypePkg + "Optional[" + col.NullableElem + "]"
					} else {
						col.InsertType = cktypePkg + "Optional[" + col.Type + "]"
					}
				}
			}
			col.NeedsValidate = col.Insertable && (col.Default || col.Option)
			if col.NeedsValidate {
				output.HasValidation = true
			}
			if col.Readable {
				output.Readable = append(output.Readable, col)
			}
			if col.Insertable {
				if col.ColRef == "" {
					col.ColRef = fallbackFunc + "[" + col.Type + "](" + col.QuotedName + ")"
				}
				insertQuoted = append(insertQuoted, col.QuotedName)
				output.Insertable = append(output.Insertable, col)
			}
			output.Columns = append(output.Columns, col)
		}
		output.QuotedInsertCols = strings.Join(insertQuoted, ", ")
		if err := tableTemplate.Execute(&body, struct {
			emittedTable
			Local                                             map[string]string
			Context, Errors, Sync, CKExec, Query, Schema, CKT string
			Operations                                        []string
		}{
			emittedTable: output,
			Local:        locals,
			Context:      ctxPkg,
			Errors:       errPkg,
			Sync:         syncPkg,
			CKExec:       ckexecPkg,
			Query:        queryPkg,
			Schema:       schemaPkg,
			CKT:          cktypePkg,
			Operations:   []string{"Flush", "Commit", "Abort"},
		}); err != nil {
			return nil, err
		}
	}

	if needFallbackCol {
		if err := fallbackTemplate.Execute(&body, struct {
			Holder, Func, Schema, CKT string
		}{
			Holder: fallbackHolder,
			Func:   fallbackFunc,
			Schema: schemaPkg,
			CKT:    cktypePkg,
		}); err != nil {
			return nil, err
		}
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "%s\n\npackage %s\n\nimport (\n", generatedHeader, p.pkg.Name())
	var stdImports, extImports []string
	for _, path := range slices.Sorted(maps.Keys(e.imports)) {
		if isStdImport(path) {
			stdImports = append(stdImports, path)
		} else {
			extImports = append(extImports, path)
		}
	}
	writeImportGroup := func(paths []string) {
		for _, path := range paths {
			if imp := e.imports[path]; imp.name != imp.declared {
				fmt.Fprintf(&out, "%s ", imp.name)
			}
			fmt.Fprintf(&out, "%q\n", path)
		}
	}
	writeImportGroup(stdImports)
	if len(stdImports) > 0 && len(extImports) > 0 {
		out.WriteByte('\n')
	}
	writeImportGroup(extImports)
	out.WriteString(")\n")
	out.Write(body.Bytes())
	data, err := format.Source(out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format generated code: %w", err)
	}
	return data, nil
}

func isStdImport(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.ContainsRune(first, '.')
}

var fallbackTemplate = template.Must(template.New("fallback").Parse(`
type {{.Holder}}[T any] struct {
	{{.Schema}}Table[{{.Holder}}[T], {{.Schema}}CapPlain]
	col {{.Schema}}Col[T]
}

func {{.Func}}[T any](name string) {{.Schema}}Col[T] {
	return {{.Schema}}Define("_", func(t *{{.Holder}}[T], d *{{.Schema}}Def[{{.Schema}}CapPlain]) {
		t.col = d.Col(name, {{.CKT}}NewType[T]("String"))
	}).col
}
`))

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
{{- $t := .Prefix -}}
{{- $ctx := .Context -}}
{{- $e := .Errors -}}
{{- $x := .CKExec -}}
{{- $q := .Query -}}
{{- $s := .Schema -}}
{{- $ckt := .CKT -}}

type {{$t}}SelectRow struct {
	{{range .Readable}}{{.Field}} {{.Type}} {{tag .Tag}}
	{{end}}
}

type {{$t}}InsertRow struct {
	{{range .Insertable}}{{.Field}} {{.InsertType}} {{tag .InsertTag}}
	{{end}}
}

func {{$t}}RowPlan() *{{$x}}RowPlan[{{$t}}SelectRow] {
	{{if .Readable -}}
	return {{$x}}Bind[{{$t}}SelectRow](func({{$l.b}} *{{$x}}Binder[{{$t}}SelectRow], {{$l.row}} *{{$t}}SelectRow) {
		{{range .Readable -}}
		{{if .ColRef -}}
		{{$l.b}}.Bind({{.ColRef}}, &{{$l.row}}.{{.Field}})
		{{else -}}
		{{$l.b}}.BindName({{.QuotedName}}, &{{$l.row}}.{{.Field}})
		{{end -}}
		{{end -}}
	})
	{{else -}}
	return {{$x}}Bind[{{$t}}SelectRow](func(*{{$x}}Binder[{{$t}}SelectRow], *{{$t}}SelectRow) {})
	{{end -}}
}

type {{$t}}BatchInserter struct {
	block *{{$x}}InsertBlock
	mu    {{.Sync}}Mutex
	{{range .Insertable}}col{{.Field}} *{{$x}}ColWriter[{{.Type}}]
	{{end}}
}

{{if .Ref -}}
func New{{$t}}BatchInserter({{$l.ctx}} {{$ctx}}Context, {{$l.bx}} {{$x}}BatchExecutor, {{$l.cols}} ...{{$s}}InsertColumn) (*{{$t}}BatchInserter, error) {
	{{$l.ib}} := {{$q}}InsertInto({{.Ref}})
{{else -}}
func New{{$t}}BatchInserter({{$l.ctx}} {{$ctx}}Context, {{$l.bx}} {{$x}}BatchExecutor, {{$l.table}} {{.SelfType}}, {{$l.cols}} ...{{$s}}InsertColumn) (*{{$t}}BatchInserter, error) {
	{{$l.ib}} := {{$q}}InsertInto({{$l.table}})
{{end -}}
	if len({{$l.cols}}) > 0 {
		{{$l.ib}} = {{$l.ib}}.Columns({{$l.cols}}...)
	}
	{{$l.spec}}, {{$l.err}} := {{$l.ib}}.BatchSpec()
	if {{$l.err}} != nil {
		return nil, {{$l.err}}
	}
	{{$l.block}}, {{$l.err}} := {{$x}}NewInsertBlock({{$l.ctx}}, {{$l.bx}}, {{$l.spec}})
	if {{$l.err}} != nil {
		return nil, {{$l.err}}
	}
	{{$l.ins}}, {{$l.err}} := New{{$t}}BatchInserterFromBlock({{$l.block}}, {{$l.spec}})
	if {{$l.err}} != nil {
		return nil, {{$e}}Join({{$l.err}}, {{$l.block}}.Close())
	}
	return {{$l.ins}}, nil
}

func New{{$t}}BatchInserterFromBlock({{$l.block}} *{{$x}}InsertBlock, {{$l.spec}} {{$q}}InsertSpec) (*{{$t}}BatchInserter, error) {
	if {{$l.block}} == nil {
		return nil, {{$e}}New("missing insert block")
	}
	{{if .Insertable -}}
	if {{$l.spec}}.Table != "" && ({{$l.spec}}.Table != {{.QuotedName}} || {{$l.spec}}.Database != {{.QuotedDB}}) {
		return nil, {{$e}}New({{printf "insert spec does not belong to table %q" .Name | printf "%q"}})
	}
	if len({{$l.spec}}.Columns) == 0 {
		return nil, {{$e}}New("insert spec has no columns")
	}
	{{$l.included}} := make(map[string]bool, len({{$l.spec}}.Columns))
	for _, {{$l.col}} := range {{$l.spec}}.Columns {
		switch {{$l.col}}.Name {
		case {{.QuotedInsertCols}}:
			{{$l.included}}[{{$l.col}}.Name] = true
		default:
			return nil, {{$e}}New("unknown writable column: " + {{$l.col}}.Name)
		}
	}
	{{$l.ins}} := &{{$t}}BatchInserter{block: {{$l.block}}}
	var {{$l.err}} error
	{{range .Insertable -}}
	if {{$l.included}}[{{.QuotedName}}] {
		if {{$l.ins}}.col{{.Field}}, {{$l.err}} = {{$l.block}}.Col({{.ColRef}}); {{$l.err}} != nil {
			return nil, {{$l.err}}
		}
	}
	{{end -}}
	return {{$l.ins}}, nil
	{{else -}}
	_ = {{$l.spec}}
	return nil, {{$e}}New("table has no insertable columns")
	{{end -}}
}

func ({{$l.b}} *{{$t}}BatchInserter) Block() *{{$x}}InsertBlock {
	if {{$l.b}} == nil {
		return nil
	}
	return {{$l.b}}.block
}

{{if .HasValidation -}}
func ({{$l.b}} *{{$t}}BatchInserter) validateRow({{$l.row}} {{$t}}InsertRow) error {
	{{range .Insertable -}}
	{{if .NeedsValidate -}}
	if {{$l.b}}.col{{.Field}} != nil {
		{{if and .Default (not .Option) (not .Nullable) -}}
		if {{$l.row}}.{{.Field}}.IsNull() {
			return {{$e}}New({{printf "column %q: non-nullable column cannot be null" .Name | printf "%q"}})
		}
		{{end -}}
		if {{$l.row}}.{{.Field}}.IsUnset() {
			return {{$e}}New({{printf "column %q is unset; Native blocks require a value for each selected column" .Name | printf "%q"}})
		}
	} else if !{{$l.row}}.{{.Field}}.IsUnset() {
		return {{$e}}New({{printf "column %q is excluded from the batch" .Name | printf "%q"}})
	}
	{{end -}}
	{{end -}}
	return nil
}

{{end -}}
{{if .Insertable -}}
func ({{$l.b}} *{{$t}}BatchInserter) appendRow({{$l.row}} {{$t}}InsertRow) {
	{{range .Insertable -}}
	if {{$l.b}}.col{{.Field}} != nil {
		{{if and .Default (not .Option) .Nullable -}}
		if {{$l.v}}, {{$l.ok}} := {{$l.row}}.{{.Field}}.Get(); {{$l.ok}} {
			{{$l.b}}.col{{.Field}}.Append({{$ckt}}SomeNullable({{$l.v}}))
		} else {
			{{$l.b}}.col{{.Field}}.Append({{$ckt}}NullValue[{{.NullableElem}}]())
		}
		{{else if and .Default (not .Option) -}}
		{{$l.v}}, _ := {{$l.row}}.{{.Field}}.Get()
		{{$l.b}}.col{{.Field}}.Append({{$l.v}})
		{{else -}}
		{{$l.b}}.col{{.Field}}.Append({{$l.row}}.{{.Field}})
		{{end -}}
	}
	{{end -}}
}

{{end -}}

func ({{$l.b}} *{{$t}}BatchInserter) Append({{$l.row}} {{$t}}InsertRow) error {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return {{$e}}New("missing insert block")
	}
	{{if .Insertable -}}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	{{if .HasValidation -}}
	if {{$l.err}} := {{$l.b}}.validateRow({{$l.row}}); {{$l.err}} != nil {
		return {{$l.err}}
	}
	{{end -}}
	{{$l.b}}.appendRow({{$l.row}})
	return nil
	{{else -}}
	_ = {{$l.row}}
	return {{$e}}New("table has no insertable columns")
	{{end -}}
}

func ({{$l.b}} *{{$t}}BatchInserter) AppendRows({{$l.rows}} []{{$t}}InsertRow) error {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return {{$e}}New("missing insert block")
	}
	{{if .Insertable -}}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	{{if .HasValidation -}}
	for _, {{$l.row}} := range {{$l.rows}} {
		if {{$l.err}} := {{$l.b}}.validateRow({{$l.row}}); {{$l.err}} != nil {
			return {{$l.err}}
		}
	}
	{{end -}}
	for _, {{$l.row}} := range {{$l.rows}} {
		{{$l.b}}.appendRow({{$l.row}})
	}
	return nil
	{{else -}}
	_ = {{$l.rows}}
	return {{$e}}New("table has no insertable columns")
	{{end -}}
}

{{range .Operations -}}
func ({{$l.b}} *{{$t}}BatchInserter) {{.}}({{$l.ctx}} {{$ctx}}Context) error {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return {{$e}}New("missing insert block")
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.block.{{.}}({{$l.ctx}})
}

{{end -}}
func ({{$l.b}} *{{$t}}BatchInserter) Reset() {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	{{$l.b}}.block.Reset()
}

func ({{$l.b}} *{{$t}}BatchInserter) Close() error {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return nil
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.block.Close()
}

func ({{$l.b}} *{{$t}}BatchInserter) Rows() int {
	if {{$l.b}} == nil || {{$l.b}}.block == nil {
		return 0
	}
	{{$l.b}}.mu.Lock()
	defer {{$l.b}}.mu.Unlock()
	return {{$l.b}}.block.Rows()
}
`))
