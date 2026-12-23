// Package expr provides immutable typed ClickHouse expressions, predicates,
// kind-constrained functions, composable aggregates, windows, and dynamic filters.
package expr

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	boolDesc, uint8Desc, uint32Desc, uint64Desc = chtype.MustParse("Bool"), chtype.MustParse("UInt8"), chtype.MustParse("UInt32"), chtype.MustParse("UInt64")
	int64Desc, float32Desc, float64Desc         = chtype.MustParse("Int64"), chtype.MustParse("Float32"), chtype.MustParse("Float64")
	stringDesc, dateDesc, jsonDesc              = chtype.MustParse("String"), chtype.MustParse("Date"), chtype.MustParse("JSON")
	arrStrDesc, arrU8Desc                       = chtype.MustParse("Array(String)"), chtype.MustParse("Array(UInt8)")
	arrF32Desc, arrF64Desc                      = chtype.MustParse("Array(Float32)"), chtype.MustParse("Array(Float64)")
	ipv4Desc, ipv6Desc                          = chtype.MustParse("IPv4"), chtype.MustParse("IPv6")
)

// Kind constraints restricting domain-specific functions at compile time.
type Signed interface{ ~int | ~int8 | ~int16 | ~int32 | ~int64 }
type Unsigned interface{ ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 }
type Integer interface{ Signed | Unsigned | cktype.Int128 | cktype.Int256 | cktype.UInt128 | cktype.UInt256 }
type Float interface{ ~float32 | ~float64 }
type Number interface{ Integer | Float }
type Summable interface{ Number | cktype.Decimal }
type Ordered interface{ Number | ~string | cktype.Decimal | cktype.Date | cktype.Date32 | cktype.Ticks64 | time.Time | cktype.UUID }
type Temporal interface{ time.Time | cktype.Date | cktype.Date32 | cktype.Ticks64 }
type DecimalLike interface{ cktype.Decimal | cktype.Nullable[cktype.Decimal] }
type DynamicLike interface{ cktype.Dynamic | cktype.Variant }
type Vector interface{ ~[]float32 | ~[]float64 }

// AnyExpr is implemented by every readable SQL expression (explicitly NOT schema.EphemeralCol).
type AnyExpr interface {
	ExprAST() ast.Expr
	TypeDesc() chtype.TypeDesc
	AliasName() string
}
type TypedExpr[T any] interface {
	AnyExpr
	exprTypeMarker(T)
}
type SelectItem interface {
	AnyExpr
	selectItemMarker()
}
type GroupItem interface {
	AnyExpr
	groupItemMarker()
}
type Filter = Bool
type groupItemBox struct{ node ast.Expr }
func (g groupItemBox) ExprAST() ast.Expr         { return g.node }
func (g groupItemBox) TypeDesc() chtype.TypeDesc { return g.node.TypeDesc() }
func (g groupItemBox) AliasName() string         { return "" }
func (g groupItemBox) groupItemMarker()          {}
func NewGroupItem(node ast.Expr) GroupItem       { return groupItemBox{node: node} }
func parseTypeDesc(typ cktype.AnyType) (chtype.TypeDesc, error) {
	if typ == nil || !typ.Valid() {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid empty ClickHouse type descriptor")
	}
	return chtype.Parse(typ.SQL())
}
func collectASTArgs(caller, name string, args []AnyExpr) ([]ast.Expr, []chtype.TypeDesc, error) {
	nodes, types := make([]ast.Expr, len(args)), make([]chtype.TypeDesc, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return nil, nil, fmt.Errorf("%s(%q): argument %d is nil or omitted", caller, name, i)
		}
		nodes[i], types[i] = a.ExprAST(), a.TypeDesc()
	}
	return nodes, types, nil
}
func validatedCall(caller, role, name string, retType cktype.AnyType, fixed chtype.TypeDesc, args []AnyExpr) (ast.FuncExpr, []chtype.TypeDesc, chtype.TypeDesc, error) {
	d := fixed
	if retType != nil {
		var err error
		if d, err = parseTypeDesc(retType); err != nil {
			return ast.FuncExpr{}, nil, d, err
		}
	}
	if err := sqllex.ValidateIdentifierRole(name, role); err != nil {
		return ast.FuncExpr{}, nil, d, err
	}
	nodes, argTypes, err := collectASTArgs(caller, name, args)
	return ast.FuncExpr{Name: name, Args: nodes, Type: d}, argTypes, d, err
}

// Expr is the immutable concrete SQL expression carrying Go type T.
type Expr[T any] struct {
	node  ast.Expr
	typ   chtype.TypeDesc
	alias string
}
func FromAST[T any](node ast.Expr, typ chtype.TypeDesc) Expr[T] {
	alias := ""
	if ae, ok := node.(ast.AliasedExpr); ok {
		alias = ae.Alias
	}
	return Expr[T]{node: node, typ: typ, alias: alias}
}
func errExpr[T any](err error, typ chtype.TypeDesc) Expr[T] { return FromAST[T](ast.ErrExpr{Err: err, Type: typ}, typ) }
func errBool(err error) Bool                                { return Bool{node: ast.ErrExpr{Err: err, Type: boolDesc}} }
func activeBool(b Bool) bool                                { return !b.omitted && b.node != nil }
func maybeNullable(d chtype.TypeDesc, wrap bool) chtype.TypeDesc {
	if wrap {
		return ast.WrapNullableDesc(d)
	}
	return d
}
func (e Expr[T]) exprTypeMarker(T)                          {}
func (e Expr[T]) selectItemMarker()                         {}
func (e Expr[T]) groupItemMarker()                          {}
func (e Expr[T]) ExprAST() ast.Expr                         { return e.node }
func (e Expr[T]) TypeDesc() chtype.TypeDesc                 { return e.typ }
func (e Expr[T]) AliasName() string                         { return e.alias }

// ResultName returns the column or alias name used for struct/block binding.
func (e Expr[T]) ResultName() string {
	if e.alias != "" {
		return e.alias
	}
	switch n := e.node.(type) {
	case ast.ColRef:
		return n.Name
	case ast.AliasRef:
		return n.Name
	case ast.ScalarCTERef:
		return n.Name
	case ast.AliasedExpr:
		return n.Alias
	case ast.LiftedNullExpr:
		if cr, ok := n.Inner.(ast.ColRef); ok {
			return cr.Name
		}
	}
	return ""
}
func (e Expr[T]) As(alias string) Expr[T] {
	inner := e.node
	if ae, ok := inner.(ast.AliasedExpr); ok {
		inner = ae.Inner
	}
	return Expr[T]{node: ast.AliasedExpr{Inner: inner, Alias: alias}, typ: e.typ, alias: alias}
}
func (e Expr[T]) cmpVal(op string, v T) Bool      { return binaryBool(e.node, op, ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) cmpEx(op string, o AnyExpr) Bool { return binaryBool(e.node, op, o.ExprAST()) }
func (e Expr[T]) between(lo, hi ast.Expr) Bool    { return Bool{node: ast.BetweenExpr{Target: e.node, Low: lo, High: hi}} }
func (e Expr[T]) suffix(op string) Bool           { return Bool{node: ast.UnaryExpr{Op: op, Inner: e.node, Suffix: true, Type: boolDesc}} }
func (e Expr[T]) Eq(v T) Bool                          { return e.cmpVal("=", v) }
func (e Expr[T]) Neq(v T) Bool                         { return e.cmpVal("!=", v) }
func (e Expr[T]) Gt(v T) Bool                          { return e.cmpVal(">", v) }
func (e Expr[T]) Gte(v T) Bool                         { return e.cmpVal(">=", v) }
func (e Expr[T]) Lt(v T) Bool                          { return e.cmpVal("<", v) }
func (e Expr[T]) Lte(v T) Bool                         { return e.cmpVal("<=", v) }
func (e Expr[T]) Between(lo, hi T) Bool                { return e.between(ast.ParamExpr{Type: e.typ, Value: lo}, ast.ParamExpr{Type: e.typ, Value: hi}) }
func (e Expr[T]) EqExpr(other TypedExpr[T]) Bool       { return e.cmpEx("=", other) }
func (e Expr[T]) NeqExpr(other TypedExpr[T]) Bool      { return e.cmpEx("!=", other) }
func (e Expr[T]) GtExpr(other TypedExpr[T]) Bool       { return e.cmpEx(">", other) }
func (e Expr[T]) GteExpr(other TypedExpr[T]) Bool      { return e.cmpEx(">=", other) }
func (e Expr[T]) LtExpr(other TypedExpr[T]) Bool       { return e.cmpEx("<", other) }
func (e Expr[T]) LteExpr(other TypedExpr[T]) Bool      { return e.cmpEx("<=", other) }
func (e Expr[T]) BetweenExpr(lo, hi TypedExpr[T]) Bool { return e.between(lo.ExprAST(), hi.ExprAST()) }
func (e Expr[T]) inValues(op string, empty Bool, vals []T) Bool {
	if len(vals) == 0 {
		return empty
	}
	elem := chtype.UnwrapStorage(e.typ)
	arrDesc, err := chtype.Parse("Array(" + elem.Format() + ")")
	if err != nil {
		return errBool(fmt.Errorf("expr.%s: cannot construct Array(%s): %w", op, elem.Format(), err))
	}
	return binaryBool(e.node, op, ast.ParamExpr{Type: arrDesc, Value: vals})
}
func (e Expr[T]) inSub(q ast.QueryNode, global, not bool) Bool {
	arity := 1
	if tup, ok := e.node.(ast.TupleExpr); ok && len(tup.Items) > 0 {
		arity = len(tup.Items)
	}
	return Bool{node: ast.InSubqueryExpr{Target: e.node, Subquery: q, Global: global, Not: not, Arity: arity}}
}
func (e Expr[T]) In(vals ...T) Bool                        { return e.inValues("IN", False(), vals) }
func (e Expr[T]) NotIn(vals ...T) Bool                     { return e.inValues("NOT IN", True(), vals) }
func (e Expr[T]) GlobalIn(vals ...T) Bool                  { return e.inValues("GLOBAL IN", False(), vals) }
func (e Expr[T]) GlobalNotIn(vals ...T) Bool               { return e.inValues("GLOBAL NOT IN", True(), vals) }
func (e Expr[T]) InSubquery(q ast.QueryNode) Bool          { return e.inSub(q, false, false) }
func (e Expr[T]) NotInSubquery(q ast.QueryNode) Bool       { return e.inSub(q, false, true) }
func (e Expr[T]) GlobalInSubquery(q ast.QueryNode) Bool    { return e.inSub(q, true, false) }
func (e Expr[T]) GlobalNotInSubquery(q ast.QueryNode) Bool { return e.inSub(q, true, true) }
func (e Expr[T]) IsNull() Bool                             { return e.suffix("IS NULL") }
func (e Expr[T]) IsNotNull() Bool                          { return e.suffix("IS NOT NULL") }
func (e Expr[T]) Asc() Order                               { return Order{node: ast.OrderNode{Expr: e.node}} }
func (e Expr[T]) Desc() Order                              { return Order{node: ast.OrderNode{Expr: e.node, Desc: true}} }
func castAST(inner ast.Expr, typ cktype.AnyType, try bool) (ast.Expr, chtype.TypeDesc) {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return ast.ErrExpr{Err: err, Type: d}, d
	}
	return ast.CastExpr{Inner: inner, Target: d, Try: try}, maybeNullable(d, try)
}
func (e Expr[T]) Cast[U any](typ cktype.Type[U]) Expr[U]                     { return FromAST[U](castAST(e.node, typ, false)) }
func (e Expr[T]) TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]] { return FromAST[cktype.Nullable[U]](castAST(e.node, typ, true)) }

// Bool is an immutable boolean SQL predicate with taint propagation for mutation safety.
type Bool struct {
	node    ast.Expr
	omitted bool
	tainted bool
}
func BoolFromAST(node ast.Expr) Bool      { return Bool{node: node} }
func (b Bool) exprTypeMarker(bool)        {}
func (b Bool) selectItemMarker()          {}
func (b Bool) groupItemMarker()           {}
func (b Bool) ExprAST() ast.Expr          { return b.node }
func (b Bool) TypeDesc() chtype.TypeDesc  { return boolDesc }
func (b Bool) AliasName() string          { return "" }
func (b Bool) IsOmitted() bool            { return b.omitted }
func (b Bool) IsTainted() bool            { return b.tainted }
func (b Bool) As(alias string) Expr[bool] { return FromAST[bool](b.node, boolDesc).As(alias) }
func (b Bool) And(others ...Bool) Bool    { return combineLogic("AND", &b, others) }
func (b Bool) Or(others ...Bool) Bool     { return combineLogic("OR", &b, others) }
func (b Bool) Not() Bool                  { return Not(b) }
func binaryBool(l ast.Expr, op string, r ast.Expr) Bool { return Bool{node: ast.BinaryExpr{Left: l, Op: op, Right: r, Type: boolDesc}} }

var (
	trueNode  = ast.BinaryExpr{Left: ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)}, Op: "=", Right: ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)}, Type: boolDesc}
	falseNode = ast.BinaryExpr{Left: ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)}, Op: "=", Right: ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)}, Type: boolDesc}
)
func True() Bool             { return Bool{node: trueNode} }
func False() Bool            { return Bool{node: falseNode} }
func Omitted() Bool          { return Bool{omitted: true, tainted: true} }
func And(preds ...Bool) Bool { return combineLogic("AND", nil, preds) }
func Or(preds ...Bool) Bool  { return combineLogic("OR", nil, preds) }
func Not(pred Bool) Bool {
	if !activeBool(pred) {
		return Omitted()
	}
	return Bool{node: ast.UnaryExpr{Op: "NOT", Inner: pred.node, Type: boolDesc}, tainted: pred.tainted}
}
func combineLogic(op string, first *Bool, rest []Bool) Bool {
	items, tainted := make([]ast.Expr, 0, len(rest)+1), false
	add := func(p Bool) {
		if !activeBool(p) {
			tainted = true
			return
		}
		tainted = tainted || p.tainted
		items = append(items, p.node)
	}
	if first != nil {
		add(*first)
	}
	for _, p := range rest {
		add(p)
	}
	if len(items) == 0 {
		return Omitted()
	}
	if len(items) == 1 {
		return Bool{node: items[0], tainted: tainted}
	}
	return Bool{node: ast.LogicExpr{Op: op, Items: items}, tainted: tainted}
}
func Opt[T any](ptr *T, fn func(T) Bool) Bool {
	if ptr == nil || fn == nil {
		return Omitted()
	}
	return fn(*ptr)
}
func sliceFilter[T any](vals []T, fn func(...T) Bool, empty Bool) Bool {
	if len(vals) == 0 || fn == nil {
		return empty
	}
	return fn(vals...)
}
func OptSlice[T any](vals []T, fn func(...T) Bool) Bool      { return sliceFilter(vals, fn, Omitted()) }
func RequiredSlice[T any](vals []T, fn func(...T) Bool) Bool { return sliceFilter(vals, fn, False()) }
func When(cond bool, fn func() Bool) Bool {
	if !cond || fn == nil {
		return Omitted()
	}
	return fn()
}

type Cursor2[A, B Ordered] struct {
	First  A
	Second B
}
func keysetCmp2[A, B Ordered](c1 TypedExpr[A], v1 A, c2 TypedExpr[B], v2 B, op string) Bool {
	e1, e2 := FromAST[A](c1.ExprAST(), c1.TypeDesc()), FromAST[B](c2.ExprAST(), c2.TypeDesc())
	return e1.cmpVal(op, v1).Or(e1.Eq(v1).And(e2.cmpVal(op, v2)))
}
func KeysetLt2[A, B Ordered](c1 TypedExpr[A], v1 A, c2 TypedExpr[B], v2 B) Bool { return keysetCmp2(c1, v1, c2, v2, "<") }
func KeysetGt2[A, B Ordered](c1 TypedExpr[A], v1 A, c2 TypedExpr[B], v2 B) Bool { return keysetCmp2(c1, v1, c2, v2, ">") }
func KeysetCursor[A, B Ordered](c1 TypedExpr[A], c2 TypedExpr[B], cursor *Cursor2[A, B], desc bool) Bool {
	if cursor == nil {
		return Omitted()
	}
	if desc {
		return keysetCmp2(c1, cursor.First, c2, cursor.Second, "<")
	}
	return keysetCmp2(c1, cursor.First, c2, cursor.Second, ">")
}
// Order represents one ORDER BY clause item with optional NULLS, COLLATE, and WITH FILL.
type Order struct{ node ast.OrderNode }
func (o Order) OrderAST() ast.OrderNode   { return o.node }
func (o Order) NullsFirst() Order         { o.node.Nulls = "FIRST"; return o }
func (o Order) NullsLast() Order          { o.node.Nulls = "LAST"; return o }
func (o Order) Collate(coll string) Order { o.node.Collate = coll; return o }
type FillOption func(*ast.FillNode)
func FillFrom(ex AnyExpr) FillOption      { return func(f *ast.FillNode) { f.From = ex.ExprAST() } }
func FillTo(ex AnyExpr) FillOption        { return func(f *ast.FillNode) { f.To = ex.ExprAST() } }
func FillStep(ex AnyExpr) FillOption      { return func(f *ast.FillNode) { f.Step = ex.ExprAST() } }
func FillStaleness(ex AnyExpr) FillOption { return func(f *ast.FillNode) { f.Staleness = ex.ExprAST() } }
func (o Order) WithFill(opts ...FillOption) Order {
	fn := &ast.FillNode{}
	for _, opt := range opts {
		if opt != nil {
			opt(fn)
		}
	}
	o.node.Fill = fn
	return o
}
func leaf[T any](typ cktype.AnyType, val any, kind uint8) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[T](err, d)
	}
	switch kind {
	case 1:
		lit := ast.LiteralExpr{Type: d, Value: val}
		if k := chtype.UnwrapValueType(d).Kind(); k == chtype.Int128 || k == chtype.Int256 || k == chtype.UInt128 || k == chtype.UInt256 {
			return FromAST[T](lit, d)
		}
		return FromAST[T](ast.CastExpr{Inner: lit, Target: d}, d)
	case 2:
		return FromAST[T](ast.ParamExpr{Type: d, Value: val}, d)
	case 3:
		return FromAST[T](ast.LambdaParamRef{Name: val.(string), Type: d}, d)
	}
	return FromAST[T](ast.LiteralExpr{Type: d, Value: val}, d)
}
func Lit[T any](typ cktype.Type[T], val T) Expr[T]               { return leaf[T](typ, val, 0) }
func TypedLit[T Integer](typ cktype.Type[T], val T) Expr[T]      { return leaf[T](typ, val, 1) }
func Param[T any](typ cktype.Type[T], val T) Expr[T]             { return leaf[T](typ, val, 2) }
func LambdaParam[T any](name string, typ cktype.Type[T]) Expr[T] { return leaf[T](typ, name, 3) }
func Interval(n int64, unit cktype.IntervalUnit) Expr[cktype.Interval] {
	node := ast.IntervalExpr{Value: n, Unit: unit}
	return FromAST[cktype.Interval](node, node.TypeDesc())
}
func Tuple(items ...AnyExpr) Expr[any] {
	nodes := make([]ast.Expr, len(items))
	for i, it := range items {
		nodes[i] = it.ExprAST()
	}
	node := ast.TupleExpr{Items: nodes}
	return FromAST[any](node, node.TypeDesc())
}
func Call[T any](name string, retType cktype.Type[T], args ...AnyExpr) Expr[T] {
	fn, _, d, err := validatedCall("expr.Call", "function", name, retType, chtype.TypeDesc{}, args)
	if err != nil {
		return errExpr[T](err, d)
	}
	return FromAST[T](fn, d)
}
func CallBool(name string, args ...AnyExpr) Bool {
	fn, _, _, err := validatedCall("expr.CallBool", "function", name, nil, boolDesc, args)
	if err != nil {
		return errBool(err)
	}
	return Bool{node: fn}
}

// Lambda represents a typed ClickHouse lambda expression `(p1, p2) -> body`.
type Lambda struct{ node ast.LambdaExpr }
func (l Lambda) LambdaAST() ast.LambdaExpr { return l.node }
func (l Lambda) AliasName() string         { return "" }
func (l Lambda) ExprAST() ast.Expr {
	if l.node.Body == nil {
		return nil
	}
	return l.node
}
func (l Lambda) TypeDesc() chtype.TypeDesc {
	if l.node.Body == nil {
		return chtype.TypeDesc{}
	}
	return l.node.TypeDesc()
}
func lambdaParamName(e AnyExpr) string {
	if lp, ok := e.ExprAST().(ast.LambdaParamRef); ok {
		return lp.Name
	}
	return strings.TrimSpace(e.AliasName())
}
func makeLambda(body AnyExpr, ps ...AnyExpr) Lambda {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = lambdaParamName(p)
	}
	return Lambda{node: ast.LambdaExpr{Params: names, Body: body.ExprAST()}}
}
func Lambda1[A, R any](p1 TypedExpr[A], body TypedExpr[R]) Lambda                    { return makeLambda(body, p1) }
func Lambda2[A, B, R any](p1 TypedExpr[A], p2 TypedExpr[B], body TypedExpr[R]) Lambda { return makeLambda(body, p1, p2) }

// CaseBuilder builds a typed SQL `CASE WHEN ... THEN ... [ELSE ...] END` expression.
type CaseBuilder[T any] struct {
	branches []ast.CaseBranchNode
	elseExpr ast.Expr
	typ      chtype.TypeDesc
	err      error
}
func Case[T any]() CaseBuilder[T] { return CaseBuilder[T]{} }
func (c *CaseBuilder[T]) capture(ex AnyExpr, label string) bool {
	if ex == nil || ex.ExprAST() == nil {
		c.err = cmp.Or(c.err, fmt.Errorf("expr.Case: %s expression is nil or omitted", label))
		return false
	}
	if !c.typ.Valid() {
		c.typ = ex.TypeDesc()
	}
	return true
}
func (c CaseBuilder[T]) When(cond Bool, then TypedExpr[T]) CaseBuilder[T] {
	if activeBool(cond) && c.capture(then, "THEN") {
		c.branches = append(slices.Clip(c.branches), ast.CaseBranchNode{When: cond.ExprAST(), Then: then.ExprAST()})
	}
	return c
}
func (c CaseBuilder[T]) Else(ex TypedExpr[T]) CaseBuilder[T] {
	if c.capture(ex, "ELSE") {
		c.elseExpr = ex.ExprAST()
	}
	return c
}
func (c CaseBuilder[T]) finish(retType chtype.TypeDesc) ast.Expr {
	if c.err != nil {
		return ast.ErrExpr{Err: c.err, Type: retType}
	}
	if len(c.branches) == 0 {
		if c.elseExpr != nil {
			return c.elseExpr
		}
		return ast.ErrExpr{Err: fmt.Errorf("expr.Case: at least one non-omitted WHEN branch is required"), Type: retType}
	}
	return ast.CaseExpr{Branches: c.branches, Else: c.elseExpr, Type: retType}
}
func (c CaseBuilder[T]) End() Expr[T] {
	ret := maybeNullable(c.typ, c.elseExpr == nil && len(c.branches) > 0 && c.err == nil)
	return FromAST[T](c.finish(ret), ret)
}
func (c CaseBuilder[T]) EndNullable() Expr[cktype.Nullable[T]] {
	ret := ast.WrapNullableDesc(c.typ)
	return FromAST[cktype.Nullable[T]](c.finish(ret), ret)
}
