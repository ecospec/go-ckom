package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
)

const (
	writable  = "WritableCol"
	computed  = "ComputedCol"
	ephemeral = "EphemeralCol"
)

type table struct {
	name, database string
	prefix, ref    string
	engine         types.Type
	columns        []*column
}

type column struct {
	name, key, role      string
	typ                  types.Type
	hasDefault, required bool
	datatype             *expression
	ref                  string
}

type expression struct {
	node   ast.Expr
	locals scope
}

type value struct {
	data any
	code *expression
}

type scope map[types.Object]value
type fields map[string]value
type builder struct {
	table table
	err   error
}

type discovery struct {
	*loadedPackage
	globals   scope
	functions map[*types.Func]*ast.FuncDecl
	active    map[*ast.FuncType]bool
	called    map[*types.Func]bool
}

func instantiated(t types.Type, path, name string) *types.Named {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != path || named.Obj().Name() != name || named.TypeArgs().Len() == 0 {
		return nil
	}
	return named
}

func discover(p *loadedPackage) ([]table, error) {
	d := discovery{loadedPackage: p, globals: make(scope), functions: make(map[*types.Func]*ast.FuncDecl), active: make(map[*ast.FuncType]bool), called: make(map[*types.Func]bool)}
	var initFuncs []*ast.FuncDecl
	var funcs []*types.Func
	for _, file := range p.files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			if fn.Name.Name == "init" {
				initFuncs = append(initFuncs, fn)
			} else {
				obj := p.info.Defs[fn.Name].(*types.Func)
				d.functions[obj] = fn
				funcs = append(funcs, obj)
			}
		}
	}
	for _, init := range p.info.InitOrder {
		values := d.evalList([]ast.Expr{init.Rhs}, nil)
		for i, lhs := range init.Lhs {
			if i < len(values) {
				d.globals[lhs] = values[i]
			}
		}
	}
	for _, fn := range initFuncs {
		values, _ := d.body(fn.Body, make(scope))
		if len(values) != 0 {
			return nil, unresolved(values[0], "schema initialization")
		}
	}

	var tables []table
	columnRefs := make(map[*column]string)
	var collect func(string, string, types.Type, value) error
	collect = func(name, ref string, typ types.Type, v value) error {
		if named := instantiated(typ, ckomPath, "Table"); named != nil {
			t, ok := v.data.(table)
			if !ok {
				return fmt.Errorf("%s: %w", ref, unresolved(v, "table declaration"))
			}
			t.prefix, t.ref, t.engine = pascal(name), ref, named.TypeArgs().At(0)
			tables = append(tables, t)
		}
		if col, ok := v.data.(*column); ok && columnRefs[col] == "" {
			if _, typ := columnType(typ); typ != nil {
				columnRefs[col] = ref
			}
		}
		if members, ok := v.data.(fields); ok {
			underlying := typ.Underlying()
			if ptr, ok := underlying.(*types.Pointer); ok {
				underlying = ptr.Elem().Underlying()
			}
			st, _ := underlying.(*types.Struct)
			if st == nil {
				return nil
			}
			for i := range st.NumFields() {
				field := st.Field(i)
				member, exists := members[field.Name()]
				if exists {
					if err := collect(field.Name(), ref+"."+field.Name(), field.Type(), member); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	for _, name := range p.pkg.Scope().Names() {
		obj, ok := p.pkg.Scope().Lookup(name).(*types.Var)
		if ok {
			if err := collect(name, name, obj.Type(), d.globals[obj]); err != nil {
				return nil, err
			}
		}
	}

	// A standalone factory has no package-level table instance to use for binding.
	for _, fn := range funcs {
		sig := fn.Signature()
		if d.called[fn] || sig.Params().Len() != 0 || sig.TypeParams().Len() != 0 || sig.Results().Len() != 1 {
			continue
		}
		engine := instantiated(sig.Results().At(0).Type(), ckomPath, "Table")
		if engine == nil {
			continue
		}
		decl := d.functions[fn]
		v := d.function(decl.Type, decl.Body, nil, nil, nil)
		t, ok := v.data.(table)
		if !ok {
			return nil, fmt.Errorf("%s: %w", fn.Name(), unresolved(v, "table factory"))
		}
		t.prefix, t.engine = pascal(fn.Name()), engine.TypeArgs().At(0)
		tables = append(tables, t)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("no ckom.Table declarations found in %s", p.pkg.Path())
	}

	slices.SortFunc(tables, func(a, b table) int { return cmp.Compare(a.prefix, b.prefix) })
	names := make(map[string]bool)
	for i := range tables {
		t := &tables[i]
		for _, name := range []string{t.prefix + "SelectRow", t.prefix + "InsertRow", t.prefix + "BatchInserter", "New" + t.prefix + "BatchInserter", "New" + t.prefix + "BatchInserterFromBatch"} {
			if t.prefix == "" || names[name] || p.pkg.Scope().Lookup(name) != nil || slices.ContainsFunc(p.files, func(file *ast.File) bool {
				return p.info.Scopes[file].Lookup(name) != nil
			}) {
				return nil, fmt.Errorf("generated name %q collides or is invalid", name)
			}
			names[name] = true
		}
		t.columns = slices.Clone(t.columns)
		selectNames, insertNames := make(map[string]bool), make(map[string]bool)
		for i, orig := range t.columns {
			col := *orig
			col.ref = columnRefs[orig]
			field := pascal(cmp.Or(col.key, col.name))
			if field == "" || (col.role != ephemeral && selectNames[field]) || (col.role != computed && insertNames[field]) {
				return nil, fmt.Errorf("%s: generated field %q collides or is invalid (column %q)", t.prefix, field, col.name)
			}
			if col.role != ephemeral {
				selectNames[field] = true
			}
			if col.role != computed {
				insertNames[field] = true
			}
			t.columns[i] = &col
		}
	}
	return tables, nil
}

func unresolved(v value, what string) error {
	if err, ok := v.data.(error); ok {
		return err
	}
	return fmt.Errorf("cannot resolve %s statically", what)
}

func (d *discovery) object(id *ast.Ident) types.Object {
	return cmp.Or(d.info.Uses[id], d.info.Defs[id])
}

func (d *discovery) lookup(obj types.Object, locals scope) value {
	if v, ok := locals[obj]; ok {
		return v
	}
	return d.globals[obj]
}

func (d *discovery) eval(node ast.Expr, locals scope) value {
	switch e := ast.Unparen(node).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if v := d.eval(e.X, locals); v.data != nil {
				return v
			}
		}
	case *ast.Ident:
		if v := d.lookup(d.object(e), locals); v.data != nil || v.code != nil {
			return v
		}
	case *ast.SelectorExpr:
		if d.info.Selections[e] != nil {
			if obj, ok := d.eval(e.X, locals).data.(fields); ok {
				return obj[e.Sel.Name]
			}
		}
	case *ast.CompositeLit:
		switch typ := d.info.TypeOf(e).Underlying().(type) {
		case *types.Struct:
			obj := make(fields)
			for i, elt := range e.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					obj[kv.Key.(*ast.Ident).Name] = d.eval(kv.Value, locals)
				} else {
					obj[typ.Field(i).Name()] = d.eval(elt, locals)
				}
			}
			return value{data: obj, code: &expression{e, maps.Clone(locals)}}
		case *types.Slice, *types.Array:
			list := make([]value, 0, len(e.Elts))
			for _, elt := range e.Elts {
				list = append(list, d.eval(elt, locals))
			}
			return value{data: list, code: &expression{e, maps.Clone(locals)}}
		}
	case *ast.CallExpr:
		if v := d.call(e, locals); v.data != nil || v.code != nil {
			return v
		}
	}
	if c := d.info.Types[node].Value; c != nil {
		return value{data: c, code: &expression{node, maps.Clone(locals)}}
	}
	return value{code: &expression{node, maps.Clone(locals)}}
}

func (d *discovery) evalList(rhs []ast.Expr, locals scope) []value {
	var values []value
	for _, expr := range rhs {
		v := d.eval(expr, locals)
		if group, ok := v.data.([]value); ok && len(rhs) == 1 {
			if _, tuple := d.info.TypeOf(expr).(*types.Tuple); tuple {
				return group
			}
		}
		values = append(values, v)
	}
	return values
}

func (d *discovery) assign(lhs ast.Expr, v value, locals scope) {
	switch dst := ast.Unparen(lhs).(type) {
	case *ast.Ident:
		obj := d.object(dst)
		if dst.Name == "_" || obj == nil {
			return
		}
		if obj.Parent() == d.pkg.Scope() {
			d.globals[obj] = v
		} else {
			locals[obj] = v
		}
	case *ast.SelectorExpr:
		current, _ := d.eval(dst.X, locals).data.(fields)
		obj := maps.Clone(current)
		if obj == nil {
			obj = make(fields)
		}
		obj[dst.Sel.Name] = v
		d.assign(dst.X, value{data: obj}, locals)
	}
}

func (d *discovery) assignList(locals scope, lhs func(int) ast.Expr, count int, rhs []ast.Expr) {
	values := d.evalList(rhs, locals)
	for i := range min(count, len(values)) {
		d.assign(lhs(i), values[i], locals)
	}
}

func (d *discovery) body(block *ast.BlockStmt, locals scope) ([]value, bool) {
	for _, stmt := range block.List {
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			v := d.eval(s.X, locals)
			if _, failed := v.data.(error); failed {
				return []value{v}, true
			}
		case *ast.AssignStmt:
			if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
				continue
			}
			d.assignList(locals, func(i int) ast.Expr { return s.Lhs[i] }, len(s.Lhs), s.Rhs)
		case *ast.DeclStmt:
			if decl, ok := s.Decl.(*ast.GenDecl); ok && decl.Tok == token.VAR {
				for _, spec := range decl.Specs {
					v := spec.(*ast.ValueSpec)
					d.assignList(locals, func(i int) ast.Expr { return v.Names[i] }, len(v.Names), v.Values)
				}
			}
		case *ast.ReturnStmt:
			return d.evalList(s.Results, locals), true
		case *ast.BlockStmt:
			if v, done := d.body(s, locals); done {
				return v, true
			}
		case *ast.IfStmt:
			if s.Init != nil {
				d.body(&ast.BlockStmt{List: []ast.Stmt{s.Init}}, locals)
			}
			cond, ok := d.eval(s.Cond, locals).data.(constant.Value)
			if ok && constant.BoolVal(cond) {
				if v, done := d.body(s.Body, locals); done {
					return v, true
				}
			} else if ok && s.Else != nil {
				if v, done := d.body(&ast.BlockStmt{List: []ast.Stmt{s.Else}}, locals); done {
					return v, true
				}
			} else if !ok && d.mutatesSchema(s) {
				return d.dynamic(s), true
			}
		default:
			if d.mutatesSchema(s) {
				return d.dynamic(s), true
			}
		}
	}
	return nil, false
}

func (d *discovery) dynamic(s ast.Stmt) []value {
	return []value{{data: fmt.Errorf("%s: cannot resolve schema-changing control flow statically", d.fset.Position(s.Pos()))}}
}

func (d *discovery) mutatesSchema(stmt ast.Stmt) bool {
	found := false
	ast.Inspect(stmt, func(node ast.Node) bool {
		if found {
			return false
		}
		switch n := node.(type) {
		case *ast.CallExpr:
			fn, _ := d.callee(n.Fun)
			if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == ckomPath && fn.Name() == "AddColumn" {
				found = true
			}
		case *ast.AssignStmt, *ast.ReturnStmt:
			ast.Inspect(n, func(node ast.Node) bool {
				expr, ok := node.(ast.Expr)
				if !ok {
					return true
				}
				if instantiated(d.info.TypeOf(expr), ckomPath, "Table") != nil {
					found = true
				}
				return !found
			})
		}
		return !found
	})
	return found
}

func (d *discovery) function(typ *ast.FuncType, body *ast.BlockStmt, locals scope, args []value, typeArgs []types.Type) value {
	if d.active[typ] {
		return value{}
	}
	d.active[typ] = true
	defer delete(d.active, typ)
	frame := locals
	if frame == nil {
		frame = make(scope)
	}
	if typ.TypeParams != nil {
		i := 0
		for _, param := range typ.TypeParams.List {
			for _, name := range param.Names {
				frame[d.object(name)] = value{data: typeArgs[i]}
				i++
			}
		}
	}
	i := 0
	for _, param := range typ.Params.List {
		for _, name := range param.Names {
			if i < len(args) {
				frame[d.object(name)] = args[i]
			}
			i++
		}
	}
	results, done := d.body(body, frame)
	if !done {
		return value{}
	}
	if len(results) == 0 && typ.Results != nil {
		for _, field := range typ.Results.List {
			for _, name := range field.Names {
				results = append(results, d.lookup(d.object(name), frame))
			}
		}
	}
	if len(results) == 1 {
		return results[0]
	}
	return value{data: results}
}

func (d *discovery) callee(expr ast.Expr) (*types.Func, *ast.SelectorExpr) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.IndexExpr:
		return d.callee(e.X)
	case *ast.IndexListExpr:
		return d.callee(e.X)
	case *ast.Ident:
		fn, _ := d.info.Uses[e].(*types.Func)
		return fn, nil
	case *ast.SelectorExpr:
		fn, _ := d.info.Uses[e.Sel].(*types.Func)
		return fn, e
	}
	return nil, nil
}

func (d *discovery) typeArgs(fun ast.Expr, locals scope) []types.Type {
	switch e := ast.Unparen(fun).(type) {
	case *ast.IndexExpr:
		return d.typeArgs(e.X, locals)
	case *ast.IndexListExpr:
		return d.typeArgs(e.X, locals)
	case *ast.SelectorExpr:
		return d.typeArgs(e.Sel, locals)
	case *ast.Ident:
		list := d.info.Instances[e].TypeArgs
		args := make([]types.Type, list.Len())
		for i := range args {
			args[i] = concreteType(list.At(i), locals)
		}
		return args
	}
	return nil
}

// The type checked inside a generic helper still contains its type parameters.
func concreteType(t types.Type, locals scope) types.Type {
	switch typ := types.Unalias(t).(type) {
	case *types.TypeParam:
		if concrete, ok := locals[typ.Obj()].data.(types.Type); ok {
			return concrete
		}
	case *types.Slice:
		return types.NewSlice(concreteType(typ.Elem(), locals))
	case *types.Array:
		return types.NewArray(concreteType(typ.Elem(), locals), typ.Len())
	case *types.Pointer:
		return types.NewPointer(concreteType(typ.Elem(), locals))
	case *types.Map:
		return types.NewMap(concreteType(typ.Key(), locals), concreteType(typ.Elem(), locals))
	case *types.Named:
		list := typ.TypeArgs()
		args := make([]types.Type, list.Len())
		changed := false
		for i := range args {
			args[i] = concreteType(list.At(i), locals)
			changed = changed || !types.Identical(list.At(i), args[i])
		}
		if changed {
			instance, err := types.Instantiate(nil, typ.Origin(), args, false)
			if err == nil {
				return instance
			}
		}
	}
	return t
}

func (d *discovery) call(call *ast.CallExpr, locals scope) value {
	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		return d.function(lit.Type, lit.Body, locals, d.evalList(call.Args, locals), nil)
	}
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && d.info.Uses[id] == types.Universe.Lookup("append") {
		base := d.eval(call.Args[0], locals)
		cols, ok := base.data.([]value)
		if !ok && !d.zeroSlice(call.Args[0], base) {
			return value{}
		}
		tail := d.evalList(call.Args[1:], locals)
		if call.Ellipsis.IsValid() {
			tail, ok = tail[0].data.([]value)
			if !ok {
				return value{}
			}
		}
		return value{data: append(slices.Clone(cols), tail...)}
	}
	fn, sel := d.callee(call.Fun)
	if fn == nil {
		return value{}
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == ckomPath {
		if v, handled := d.dsl(fn, sel, call, locals); handled {
			return v
		}
	}
	if decl := d.functions[fn.Origin()]; decl != nil {
		d.called[fn.Origin()] = true
		v := d.function(decl.Type, decl.Body, nil, d.evalList(call.Args, locals), d.typeArgs(call.Fun, locals))
		switch v.data.(type) {
		case table, *builder, *column, fields, []value, constant.Value, error:
			return v
		}
		// Preserve the call itself when a data type helper can be replayed in the generated file.
	}
	return value{}
}

func (d *discovery) dsl(fn *types.Func, sel *ast.SelectorExpr, call *ast.CallExpr, locals scope) (value, bool) {
	name := fn.Name()
	arg := func(i int) value { return d.eval(call.Args[i], locals) }
	if fn.Signature().Recv() != nil {
		if sel == nil || d.info.Selections[sel] == nil || d.info.Selections[sel].Kind() != types.MethodVal {
			return value{}, false
		}
		switch name {
		case "Build":
			v := d.eval(sel.X, locals)
			if b, ok := v.data.(*builder); ok {
				if b.err != nil {
					return value{data: b.err}, true
				}
				return d.options(b.table, call, 0, locals, true), true
			}
			return value{data: unresolved(v, "table builder")}, true
		case "WithOptions":
			v := d.eval(sel.X, locals)
			if t, ok := v.data.(table); ok {
				return d.options(t, call, 0, locals, false), true
			}
			return v, true
		case "Key", "Default", "DefaultExpr", "RequiredOnInsert", "Materialized", "Alias", "Ephemeral", "Codec", "TTL", "Comment":
			role, typ := columnType(d.info.TypeOf(call))
			if typ == nil {
				return value{}, false
			}
			v := d.eval(sel.X, locals)
			col, ok := v.data.(*column)
			if !ok {
				return v, true
			}
			next := *col
			next.role, next.typ = role, concreteType(typ, locals)
			switch name {
			case "Key":
				v := arg(0)
				key, ok := stringValue(v)
				if !ok {
					return value{data: unresolved(v, "column key")}, true
				}
				next.key = key
			case "Default", "DefaultExpr":
				next.hasDefault = true
			case "RequiredOnInsert":
				next.required = true
			}
			return value{data: &next}, true
		}
		return value{}, false
	}
	switch name {
	case "NewTable", "NewTableIn", "NewTableBuilder", "NewTableBuilderIn":
		var t table
		index := 0
		if name == "NewTableIn" || name == "NewTableBuilderIn" {
			v := arg(0)
			db, ok := stringValue(v)
			if !ok {
				return value{data: unresolved(v, "table database")}, true
			}
			t.database, index = db, 1
		}
		v := arg(index)
		physical, ok := stringValue(v)
		if !ok {
			return value{data: unresolved(v, "table name")}, true
		}
		t.name = physical
		if name == "NewTableBuilder" || name == "NewTableBuilderIn" {
			return value{data: &builder{table: t}}, true
		}
		return d.options(t, call, index+2, locals, false), true
	case "Column":
		v := arg(0)
		physical, ok := stringValue(v)
		if !ok {
			return value{data: unresolved(v, "physical column name")}, true
		}
		return value{data: &column{name: physical, role: writable, typ: concreteType(instantiated(d.info.TypeOf(call), ckomPath, writable).TypeArgs().At(0), locals), datatype: &expression{call.Args[1], maps.Clone(locals)}}}, true
	case "AddColumn":
		tb := arg(0)
		if b, ok := tb.data.(*builder); ok {
			v := arg(1)
			if col, ok := v.data.(*column); ok {
				b.table.columns = append(b.table.columns, col)
			} else {
				// Preserve the source error until Build consumes the builder.
				b.err = cmp.Or(b.err, unresolved(v, "builder column"))
			}
			return v, true
		}
		return value{data: unresolved(tb, "table builder")}, true
	case "BindWritable", "BindComputed", "BindEphemeral", "ColFrom":
		return arg(1), true
	}
	return value{}, false
}

func (d *discovery) options(t table, call *ast.CallExpr, start int, locals scope, appendColumns bool) value {
	if start == len(call.Args) {
		return value{data: t}
	}
	if len(call.Args)-start > 1 {
		return value{data: fmt.Errorf("expected at most one table options value")}
	}
	v := d.eval(call.Args[start], locals)
	if call.Ellipsis.IsValid() {
		opts, ok := v.data.([]value)
		if !ok {
			if d.zeroSlice(call.Args[start], v) {
				return value{data: t}
			}
			return value{data: unresolved(v, "variadic table options")}
		}
		switch len(opts) {
		case 0:
			return value{data: t}
		case 1:
		default:
			return value{data: fmt.Errorf("expected at most one table options value")}
		}
		v = opts[0]
	}
	opts, ok := v.data.(fields)
	if !ok {
		if v.code != nil && d.zeroVariable(v.code.node, v) {
			return value{data: t}
		}
		return value{data: unresolved(v, "table options")}
	}
	cols, hasColumns := opts["Columns"]
	if !hasColumns || (cols.code != nil && d.zeroSlice(cols.code.node, cols)) {
		return value{data: t}
	}
	list, ok := cols.data.([]value)
	if !ok {
		return value{data: unresolved(cols, "table columns")}
	}
	var columns []*column
	if appendColumns {
		columns = slices.Clone(t.columns)
	}
	for _, v := range list {
		col, ok := v.data.(*column)
		if !ok {
			return value{data: unresolved(v, "table column")}
		}
		columns = append(columns, col)
	}
	t.columns = columns
	return value{data: t}
}

func (d *discovery) zeroSlice(node ast.Expr, v value) bool {
	if v.data != nil {
		return false
	}
	if d.info.Types[node].IsNil() {
		return true
	}
	_, slice := d.info.TypeOf(node).Underlying().(*types.Slice)
	return slice && d.zeroVariable(node, v)
}

func (d *discovery) zeroVariable(node ast.Expr, v value) bool {
	id, ok := ast.Unparen(node).(*ast.Ident)
	if !ok || v.code == nil || v.code.node != node {
		return false
	}
	_, variable := d.object(id).(*types.Var)
	return variable
}

func columnType(t types.Type) (string, types.Type) {
	for _, role := range []string{writable, computed, ephemeral} {
		if n := instantiated(t, ckomPath, role); n != nil {
			return role, n.TypeArgs().At(0)
		}
	}
	return "", nil
}

func stringValue(v value) (string, bool) {
	c, ok := v.data.(constant.Value)
	if !ok || c.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(c), true
}
