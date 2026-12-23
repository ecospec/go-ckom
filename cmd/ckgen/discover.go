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
	roleWritable     = "writable"
	roleMaterialized = "materialized"
	roleAlias        = "alias"
	roleEphemeral    = "ephemeral"
)

type table struct {
	name, database string
	temporary      bool
	prefix, ref    string
	selfType       types.Type
	capType        types.Type
	columns        []*column
}

type column struct {
	name        string
	structField string
	role        string
	typ         types.Type
	hasDefault  bool
}

type value struct {
	data any
	node ast.Expr
}

type scope map[types.Object]value
type fields map[string]value

type structObj struct {
	members fields
}

type tableDef struct {
	table    table
	colNames map[string]bool
	err      error
}

type funcVal struct {
	fn       *types.Func
	typ      *ast.FuncType
	body     *ast.BlockStmt
	locals   scope
	typeArgs []types.Type
}

type colOption struct {
	hasDefault bool
}

type aliasedTable struct{}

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

func embeddedSchemaTable(t types.Type) (selfType, capType types.Type, ok bool) {
	if t == nil {
		return nil, nil, false
	}
	unaliased := types.Unalias(t)
	if named := instantiated(unaliased, schemaPath, "Table"); named != nil && named.TypeArgs().Len() == 2 {
		return named.TypeArgs().At(0), named.TypeArgs().At(1), true
	}
	st, ok := unaliased.Underlying().(*types.Struct)
	if !ok {
		return nil, nil, false
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Embedded() {
			continue
		}
		if named := instantiated(f.Type(), schemaPath, "Table"); named != nil && named.TypeArgs().Len() == 2 {
			if types.Identical(unaliased, types.Unalias(named.TypeArgs().At(0))) {
				return t, named.TypeArgs().At(1), true
			}
		}
	}
	return nil, nil, false
}

func isSchemaDefPtr(t types.Type) bool {
	if t == nil {
		return false
	}
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	return instantiated(t, schemaPath, "Def") != nil
}

func discover(p *loadedPackage) ([]table, error) {
	d := discovery{
		loadedPackage: p,
		globals:       make(scope),
		functions:     make(map[*types.Func]*ast.FuncDecl),
		active:        make(map[*ast.FuncType]bool),
		called:        make(map[*types.Func]bool),
	}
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
				continue
			}
			obj := p.info.Defs[fn.Name].(*types.Func)
			d.functions[obj] = fn
			funcs = append(funcs, obj)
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
	var collect func(string, string, types.Type, value) error
	collect = func(name, ref string, typ types.Type, v value) error {
		if _, isAlias := v.data.(aliasedTable); isAlias {
			return nil
		}
		if _, capType, isTbl := embeddedSchemaTable(typ); isTbl {
			t, ok := v.data.(table)
			if !ok {
				return fmt.Errorf("%s: %w", ref, unresolved(v, "table declaration"))
			}
			t.prefix = pascal(name)
			t.ref = ref
			t.selfType = typ
			t.capType = capType
			tables = append(tables, t)
			return nil
		}
		members := structMembers(v.data)
		if members == nil {
			return nil
		}
		underlying := types.Unalias(typ).Underlying()
		if ptr, ok := underlying.(*types.Pointer); ok {
			underlying = types.Unalias(ptr.Elem()).Underlying()
		}
		st, _ := underlying.(*types.Struct)
		if st == nil {
			return nil
		}
		for i := range st.NumFields() {
			field := st.Field(i)
			member, exists := members[field.Name()]
			if !exists {
				continue
			}
			if err := collect(field.Name(), ref+"."+field.Name(), field.Type(), member); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range p.pkg.Scope().Names() {
		obj, ok := p.pkg.Scope().Lookup(name).(*types.Var)
		if !ok {
			continue
		}
		if err := collect(name, name, obj.Type(), d.globals[obj]); err != nil {
			return nil, err
		}
	}

	// Standalone 0-arg factory functions have no package-level table instance.
	for _, fn := range funcs {
		sig := fn.Signature()
		if d.called[fn] || sig.Params().Len() != 0 || sig.TypeParams().Len() != 0 || sig.Results().Len() != 1 {
			continue
		}
		resType := sig.Results().At(0).Type()
		_, capType, isTbl := embeddedSchemaTable(resType)
		if !isTbl {
			continue
		}
		decl := d.functions[fn]
		v := d.function(decl.Type, decl.Body, nil, nil, nil, false)
		if _, isAlias := v.data.(aliasedTable); isAlias {
			continue
		}
		t, ok := v.data.(table)
		if !ok {
			return nil, fmt.Errorf("%s: %w", fn.Name(), unresolved(v, "table factory"))
		}
		t.prefix = pascal(fn.Name())
		t.selfType = resType
		t.capType = capType
		tables = append(tables, t)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("no schema.Table declarations found in %s", p.pkg.Path())
	}

	slices.SortFunc(tables, func(a, b table) int { return cmp.Compare(a.prefix, b.prefix) })
	names := make(map[string]bool)
	for i := range tables {
		t := &tables[i]
		for _, name := range generatedSymbolNames(t.prefix) {
			if t.prefix == "" || names[name] || p.pkg.Scope().Lookup(name) != nil || slices.ContainsFunc(p.files, func(file *ast.File) bool {
				return p.info.Scopes[file].Lookup(name) != nil
			}) {
				return nil, fmt.Errorf("generated name %q collides or is invalid", name)
			}
			names[name] = true
		}
		t.columns = slices.Clone(t.columns)
		selectNames, insertNames := make(map[string]bool), make(map[string]bool)
		for j, orig := range t.columns {
			col := *orig
			field := columnFieldName(&col)
			if field == "" || (col.role != roleEphemeral && selectNames[field]) || (!isComputedRole(col.role) && insertNames[field]) {
				return nil, fmt.Errorf("%s: generated field %q collides or is invalid (column %q)", t.prefix, field, col.name)
			}
			if col.role != roleEphemeral {
				selectNames[field] = true
			}
			if !isComputedRole(col.role) {
				insertNames[field] = true
			}
			t.columns[j] = &col
		}
	}
	return tables, nil
}

func generatedSymbolNames(prefix string) []string {
	return []string{
		prefix + "SelectRow",
		prefix + "InsertRow",
		prefix + "RowPlan",
		prefix + "BatchInserter",
		"New" + prefix + "BatchInserter",
		"New" + prefix + "BatchInserterFromBlock",
	}
}

func isComputedRole(role string) bool {
	return role == roleMaterialized || role == roleAlias
}

func columnFieldName(col *column) string {
	if col.structField != "" && token.IsExported(col.structField) {
		return col.structField
	}
	return pascal(col.name)
}

func structMembers(data any) fields {
	switch m := data.(type) {
	case fields:
		return m
	case *structObj:
		if m != nil {
			return m.members
		}
	}
	return nil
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
			v := d.eval(e.X, locals)
			if m, ok := v.data.(fields); ok {
				return value{data: &structObj{members: m}, node: node}
			}
			if v.data != nil {
				return v
			}
		}
	case *ast.StarExpr:
		if v := d.eval(e.X, locals); v.data != nil {
			return v
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			lv := d.eval(e.X, locals)
			rv := d.eval(e.Y, locals)
			if ls, lok := stringValue(lv); lok {
				if rs, rok := stringValue(rv); rok {
					return value{data: constant.MakeString(ls + rs), node: node}
				}
			}
		}
	case *ast.FuncLit:
		return value{data: funcVal{typ: e.Type, body: e.Body, locals: maps.Clone(locals)}, node: node}
	case *ast.IndexExpr, *ast.IndexListExpr:
		if fn, _ := d.callee(e); fn != nil {
			if decl := d.functions[fn.Origin()]; decl != nil {
				return value{
					data: funcVal{fn: fn.Origin(), typ: decl.Type, body: decl.Body, typeArgs: d.typeArgs(e, locals)},
					node: node,
				}
			}
		}
	case *ast.Ident:
		obj := d.object(e)
		if v := d.lookup(obj, locals); v.data != nil || v.node != nil {
			return v
		}
		if fn, ok := obj.(*types.Func); ok {
			if decl := d.functions[fn.Origin()]; decl != nil {
				return value{
					data: funcVal{fn: fn.Origin(), typ: decl.Type, body: decl.Body, typeArgs: d.typeArgs(e, locals)},
					node: node,
				}
			}
		}
	case *ast.SelectorExpr:
		if d.info.Selections[e] != nil {
			if obj := structMembers(d.eval(e.X, locals).data); obj != nil {
				return obj[e.Sel.Name]
			}
		}
	case *ast.CompositeLit:
		switch typ := types.Unalias(d.info.TypeOf(e)).Underlying().(type) {
		case *types.Struct:
			obj := make(fields)
			for i, elt := range e.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					obj[kv.Key.(*ast.Ident).Name] = d.eval(kv.Value, locals)
				} else {
					obj[typ.Field(i).Name()] = d.eval(elt, locals)
				}
			}
			return value{data: obj, node: node}
		case *types.Slice, *types.Array:
			list := make([]value, 0, len(e.Elts))
			for _, elt := range e.Elts {
				list = append(list, d.eval(elt, locals))
			}
			return value{data: list, node: node}
		}
	case *ast.CallExpr:
		if v := d.call(e, locals); v.data != nil || v.node != nil {
			return v
		}
	}
	if c := d.info.Types[node].Value; c != nil {
		return value{data: c, node: node}
	}
	return value{node: node}
}

func (d *discovery) evalList(rhs []ast.Expr, locals scope) []value {
	var values []value
	for _, ex := range rhs {
		v := d.eval(ex, locals)
		if group, ok := v.data.([]value); ok && len(rhs) == 1 {
			if _, tuple := d.info.TypeOf(ex).(*types.Tuple); tuple {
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
		target := d.eval(dst.X, locals)
		if so, ok := target.data.(*structObj); ok && so != nil {
			if so.members == nil {
				so.members = make(fields)
			}
			so.members[dst.Sel.Name] = v
			return
		}
		current, _ := target.data.(fields)
		obj := maps.Clone(current)
		if obj == nil {
			obj = make(fields)
		}
		obj[dst.Sel.Name] = v
		d.assign(dst.X, value{data: obj}, locals)
	}
}

func (d *discovery) assignList(locals scope, lhs func(int) ast.Expr, count int, rhs []ast.Expr) error {
	values := d.evalList(rhs, locals)
	for _, v := range values {
		if err, failed := v.data.(error); failed {
			return err
		}
	}
	for i := range min(count, len(values)) {
		d.assign(lhs(i), values[i], locals)
	}
	return nil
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
			if err := d.assignList(locals, func(i int) ast.Expr { return s.Lhs[i] }, len(s.Lhs), s.Rhs); err != nil {
				return []value{{data: err}}, true
			}
		case *ast.DeclStmt:
			if decl, ok := s.Decl.(*ast.GenDecl); ok && decl.Tok == token.VAR {
				for _, spec := range decl.Specs {
					v := spec.(*ast.ValueSpec)
					if err := d.assignList(locals, func(i int) ast.Expr { return v.Names[i] }, len(v.Names), v.Values); err != nil {
						return []value{{data: err}}, true
					}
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
				if v, done := d.body(&ast.BlockStmt{List: []ast.Stmt{s.Init}}, locals); done {
					return v, true
				}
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
			if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == schemaPath {
				switch fn.Name() {
				case "Define", "DefineIn", "DefineTemporary", "Col", "Materialized", "Alias", "Ephemeral":
					found = true
					return false
				}
			}
			for _, arg := range n.Args {
				if isSchemaDefPtr(d.info.TypeOf(arg)) {
					found = true
					return false
				}
			}
		case *ast.AssignStmt, *ast.ReturnStmt:
			ast.Inspect(n, func(inner ast.Node) bool {
				ex, ok := inner.(ast.Expr)
				if !ok {
					return true
				}
				if _, _, isTbl := embeddedSchemaTable(d.info.TypeOf(ex)); isTbl {
					found = true
				}
				return !found
			})
		}
		return !found
	})
	return found
}

func (d *discovery) invokeFunc(fv funcVal, args []value, ellipsis bool) value {
	if fv.fn != nil {
		d.called[fv.fn] = true
	}
	return d.function(fv.typ, fv.body, maps.Clone(fv.locals), args, fv.typeArgs, ellipsis)
}

func (d *discovery) function(typ *ast.FuncType, body *ast.BlockStmt, locals scope, args []value, typeArgs []types.Type, ellipsis bool) value {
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
				if i < len(typeArgs) {
					frame[d.object(name)] = value{data: typeArgs[i]}
				}
				i++
			}
		}
	}
	if typ.Params != nil {
		i := 0
		for pIdx, param := range typ.Params.List {
			_, isVariadic := param.Type.(*ast.Ellipsis)
			if len(param.Names) == 0 {
				i++
				continue
			}
			for _, name := range param.Names {
				if isVariadic && pIdx == len(typ.Params.List)-1 && !ellipsis {
					if i <= len(args) {
						frame[d.object(name)] = value{data: slices.Clone(args[i:])}
					} else {
						frame[d.object(name)] = value{data: []value(nil)}
					}
					i = len(args)
					continue
				}
				if i < len(args) {
					frame[d.object(name)] = args[i]
				}
				i++
			}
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

func (d *discovery) callee(ex ast.Expr) (*types.Func, *ast.SelectorExpr) {
	switch e := ast.Unparen(ex).(type) {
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

// concreteType substitutes type parameters captured from generic helpers.
func concreteType(t types.Type, locals scope) types.Type {
	if t == nil {
		return nil
	}
	switch typ := types.Unalias(t).(type) {
	case *types.TypeParam:
		if concrete, ok := locals[typ.Obj()].data.(types.Type); ok {
			return concrete
		}
	case *types.Slice:
		elem := concreteType(typ.Elem(), locals)
		if !types.Identical(elem, typ.Elem()) {
			return types.NewSlice(elem)
		}
	case *types.Array:
		elem := concreteType(typ.Elem(), locals)
		if !types.Identical(elem, typ.Elem()) {
			return types.NewArray(elem, typ.Len())
		}
	case *types.Pointer:
		elem := concreteType(typ.Elem(), locals)
		if !types.Identical(elem, typ.Elem()) {
			return types.NewPointer(elem)
		}
	case *types.Map:
		k := concreteType(typ.Key(), locals)
		v := concreteType(typ.Elem(), locals)
		if !types.Identical(k, typ.Key()) || !types.Identical(v, typ.Elem()) {
			return types.NewMap(k, v)
		}
	case *types.Named:
		list := typ.TypeArgs()
		if list.Len() == 0 {
			return t
		}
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
		return d.function(lit.Type, lit.Body, maps.Clone(locals), d.evalList(call.Args, locals), nil, call.Ellipsis.IsValid())
	}
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && d.info.Uses[id] == types.Universe.Lookup("append") {
		base := d.eval(call.Args[0], locals)
		items, ok := base.data.([]value)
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
		return value{data: append(slices.Clone(items), tail...)}
	}
	fn, sel := d.callee(call.Fun)
	if fn == nil {
		if fv, ok := d.eval(call.Fun, locals).data.(funcVal); ok {
			return d.invokeFunc(fv, d.evalList(call.Args, locals), call.Ellipsis.IsValid())
		}
		return value{}
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == schemaPath {
		if v, handled := d.dsl(fn, sel, call, locals); handled {
			return v
		}
	}
	if decl := d.functions[fn.Origin()]; decl != nil {
		d.called[fn.Origin()] = true
		v := d.function(decl.Type, decl.Body, nil, d.evalList(call.Args, locals), d.typeArgs(call.Fun, locals), call.Ellipsis.IsValid())
		switch v.data.(type) {
		case table, *tableDef, *column, fields, *structObj, []value, colOption, aliasedTable, constant.Value, error:
			return v
		}
	}
	return value{}
}

func (d *discovery) dsl(fn *types.Func, sel *ast.SelectorExpr, call *ast.CallExpr, locals scope) (value, bool) {
	name := fn.Name()
	if fn.Signature().Recv() != nil {
		if sel == nil || d.info.Selections[sel] == nil || d.info.Selections[sel].Kind() != types.MethodVal {
			return value{}, false
		}
		switch name {
		case "As":
			if _, _, isTbl := embeddedSchemaTable(d.info.TypeOf(call)); isTbl {
				return value{data: aliasedTable{}}, true
			}
		case "Col", "Materialized", "Alias", "Ephemeral":
			return d.dslColumn(name, sel, call, locals), true
		case "Engine", "OrderBy", "PartitionBy", "PrimaryKey", "SampleBy", "Index", "Projection", "TTL", "Settings":
			return value{}, true
		}
		return value{}, false
	}

	switch name {
	case "Define", "DefineIn", "DefineTemporary":
		return d.dslDefine(name, call, locals), true
	case "Default":
		return value{data: colOption{hasDefault: true}}, true
	case "Codec":
		return value{data: colOption{}}, true
	}
	return value{}, false
}

func (d *discovery) dslDefine(name string, call *ast.CallExpr, locals scope) value {
	var db string
	nameIdx, fnIdx := 0, 1
	if name == "DefineIn" {
		v := d.eval(call.Args[0], locals)
		var ok bool
		db, ok = stringValue(v)
		if !ok {
			return value{data: unresolved(v, "table database")}
		}
		nameIdx, fnIdx = 1, 2
	}
	v := d.eval(call.Args[nameIdx], locals)
	physical, ok := stringValue(v)
	if !ok {
		return value{data: unresolved(v, "table name")}
	}
	selfType := concreteType(d.info.TypeOf(call), locals)
	_, capType, isTbl := embeddedSchemaTable(selfType)
	if !isTbl {
		return value{data: fmt.Errorf("cannot resolve table type %v", selfType)}
	}
	def := &tableDef{
		table: table{
			name:      physical,
			database:  db,
			temporary: name == "DefineTemporary",
			selfType:  selfType,
			capType:   capType,
		},
		colNames: make(map[string]bool),
	}
	tblObj := &structObj{members: make(fields)}

	fnExpr := call.Args[fnIdx]
	if !d.info.Types[fnExpr].IsNil() {
		fnVal := d.eval(fnExpr, locals)
		fv, ok := fnVal.data.(funcVal)
		if !ok {
			return value{data: unresolved(fnVal, "table initializer")}
		}
		res := d.invokeFunc(fv, []value{{data: tblObj}, {data: def}}, false)
		if err, failed := res.data.(error); failed {
			return value{data: err}
		}
	}
	if def.err != nil {
		return value{data: def.err}
	}
	if st, ok := types.Unalias(selfType).Underlying().(*types.Struct); ok {
		for i := range st.NumFields() {
			field := st.Field(i)
			if member, exists := tblObj.members[field.Name()]; exists {
				if col, ok := member.data.(*column); ok && col.structField == "" {
					col.structField = field.Name()
				}
			}
		}
	}
	return value{data: def.table}
}

func (d *discovery) dslColumn(method string, sel *ast.SelectorExpr, call *ast.CallExpr, locals scope) value {
	recv := d.eval(sel.X, locals)
	def, ok := recv.data.(*tableDef)
	if !ok {
		return value{data: unresolved(recv, "table definition")}
	}
	v := d.eval(call.Args[0], locals)
	physical, ok := stringValue(v)
	if !ok {
		err := unresolved(v, "physical column name")
		def.err = cmp.Or(def.err, err)
		return value{data: err}
	}
	role, typ := columnRoleAndType(method, d.info.TypeOf(call))
	if typ == nil {
		err := fmt.Errorf("cannot resolve type for column %q", physical)
		def.err = cmp.Or(def.err, err)
		return value{data: err}
	}
	if def.colNames[physical] {
		err := fmt.Errorf("duplicate column %q in table %q", physical, def.table.name)
		def.err = cmp.Or(def.err, err)
		return value{data: err}
	}
	def.colNames[physical] = true

	var hasDefault bool
	if method == "Col" && len(call.Args) > 2 {
		var err error
		hasDefault, err = d.parseColOptions(call, 2, locals)
		if err != nil {
			def.err = cmp.Or(def.err, err)
			return value{data: err}
		}
	}
	col := &column{
		name:       physical,
		role:       role,
		typ:        concreteType(typ, locals),
		hasDefault: hasDefault,
	}
	def.table.columns = append(def.table.columns, col)
	return value{data: col}
}

func (d *discovery) parseColOptions(call *ast.CallExpr, start int, locals scope) (bool, error) {
	var hasDefault bool
	for i := start; i < len(call.Args); i++ {
		argNode := call.Args[i]
		v := d.eval(argNode, locals)
		if i == len(call.Args)-1 && call.Ellipsis.IsValid() {
			if d.zeroSlice(argNode, v) {
				continue
			}
			list, ok := v.data.([]value)
			if !ok {
				return false, unresolved(v, "variadic column options")
			}
			for _, item := range list {
				opt, ok := d.resolveColOption(item, nil)
				if !ok {
					return false, unresolved(item, "column option")
				}
				hasDefault = hasDefault || opt.hasDefault
			}
			continue
		}
		opt, ok := d.resolveColOption(v, argNode)
		if !ok {
			return false, unresolved(v, "column option")
		}
		hasDefault = hasDefault || opt.hasDefault
	}
	return hasDefault, nil
}

func (d *discovery) resolveColOption(v value, node ast.Expr) (colOption, bool) {
	if opt, ok := v.data.(colOption); ok {
		return opt, true
	}
	if node != nil && d.info.Types[node].IsNil() {
		return colOption{}, true
	}
	if v.node != nil && d.info.Types[v.node].IsNil() {
		return colOption{}, true
	}
	return colOption{}, false
}

func columnRoleAndType(method string, t types.Type) (string, types.Type) {
	switch method {
	case "Col":
		if n := instantiated(t, schemaPath, "Col"); n != nil {
			return roleWritable, n.TypeArgs().At(0)
		}
	case "Materialized":
		if n := instantiated(t, schemaPath, "ComputedCol"); n != nil {
			return roleMaterialized, n.TypeArgs().At(0)
		}
	case "Alias":
		if n := instantiated(t, schemaPath, "ComputedCol"); n != nil {
			return roleAlias, n.TypeArgs().At(0)
		}
	case "Ephemeral":
		if n := instantiated(t, schemaPath, "EphemeralCol"); n != nil {
			return roleEphemeral, n.TypeArgs().At(0)
		}
	}
	return "", nil
}

func (d *discovery) zeroSlice(node ast.Expr, v value) bool {
	if v.data != nil {
		return false
	}
	if d.info.Types[node].IsNil() {
		return true
	}
	_, slice := types.Unalias(d.info.TypeOf(node)).Underlying().(*types.Slice)
	return slice && d.zeroVariable(node, v)
}

func (d *discovery) zeroVariable(node ast.Expr, v value) bool {
	id, ok := ast.Unparen(node).(*ast.Ident)
	if !ok || v.node != node {
		return false
	}
	_, variable := d.object(id).(*types.Var)
	return variable
}

func stringValue(v value) (string, bool) {
	c, ok := v.data.(constant.Value)
	if !ok || c.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(c), true
}
