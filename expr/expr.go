// Package expr provides immutable typed ClickHouse expressions, predicates,
// kind-constrained functions, composable aggregates, windows, and dynamic filters.
package expr

import (
	"fmt"
	"slices"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	boolDesc, uint8Desc, uint64Desc     = chtype.MustParse("Bool"), chtype.MustParse("UInt8"), chtype.MustParse("UInt64")
	uint32Desc                          = chtype.MustParse("UInt32")
	int64Desc, float32Desc, float64Desc = chtype.MustParse("Int64"), chtype.MustParse("Float32"), chtype.MustParse("Float64")
	stringDesc, dateDesc                = chtype.MustParse("String"), chtype.MustParse("Date")
	arrF32Desc, arrF64Desc              = chtype.MustParse("Array(Float32)"), chtype.MustParse("Array(Float64)")
)

const (
	flagBoolOmitted uint8 = 1 << 6
	flagBoolTainted uint8 = 1 << 7
)

var (
	omittedBoolNode = &ast.Node{Kind: ast.KindInvalid, Flags: flagBoolOmitted | flagBoolTainted}
	trueNode        = ast.BinaryNode(ast.LitNode(uint8Desc, uint8(1)), "=", ast.LitNode(uint8Desc, uint8(1)), false, boolDesc)
	falseNode       = ast.BinaryNode(ast.LitNode(uint8Desc, uint8(0)), "=", ast.LitNode(uint8Desc, uint8(1)), false, boolDesc)
)

type (
	Signed interface {
		~int | ~int8 | ~int16 | ~int32 | ~int64
	}
	Unsigned interface {
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
	}
	Integer interface {
		Signed | Unsigned | cktype.Int128 | cktype.Int256 | cktype.UInt128 | cktype.UInt256
	}
	Float          interface{ ~float32 | ~float64 }
	Number         interface{ Integer | Float }
	Summable       interface{ Number | cktype.Decimal }
	nullableNumber interface {
		cktype.Nullable[int8] | cktype.Nullable[int16] | cktype.Nullable[int32] | cktype.Nullable[int64] |
			cktype.Nullable[uint8] | cktype.Nullable[uint16] | cktype.Nullable[uint32] | cktype.Nullable[uint64] |
			cktype.Nullable[float32] | cktype.Nullable[float64] |
			cktype.Nullable[cktype.Int128] | cktype.Nullable[cktype.Int256] | cktype.Nullable[cktype.UInt128] | cktype.Nullable[cktype.UInt256]
	}
	summableInput interface {
		Summable | nullableNumber | cktype.Nullable[cktype.Decimal]
	}
	orderedInput interface {
		Ordered | nullableNumber | cktype.Nullable[string] | cktype.Nullable[cktype.Decimal] |
			cktype.Nullable[cktype.Date] | cktype.Nullable[cktype.Date32] | cktype.Nullable[cktype.Ticks64] |
			cktype.Nullable[time.Time] | cktype.Nullable[cktype.UUID]
	}
	Ordered interface {
		Number | ~string | cktype.Decimal | cktype.Date | cktype.Date32 | cktype.Ticks64 | time.Time | cktype.UUID
	}
	Temporal interface {
		time.Time | cktype.Date | cktype.Date32 | cktype.Ticks64
	}
	StringLike interface {
		~string | cktype.Nullable[string]
	}
	DecimalLike interface {
		cktype.Decimal | cktype.Nullable[cktype.Decimal]
	}
	DynamicLike interface {
		cktype.Dynamic | cktype.Variant
	}

	AnyExpr interface {
		ExprAST() ast.Expr
		TypeDesc() chtype.TypeDesc
		AliasName() string
	}
	TypedExpr[T any] interface {
		AnyExpr
		exprTypeMarker(T)
	}
	SelectItem interface {
		AnyExpr
		selectItemMarker()
	}
	Filter      = Bool
	Expr[T any] struct{ n *ast.Node }
	Bool        struct{ n *ast.Node }
	Lambda      struct{ n *ast.Node }
	Order       struct{ node ast.OrderNode }
)

func parseTypeDesc(typ cktype.AnyType) (chtype.TypeDesc, error) {
	if typ == nil || !typ.Valid() {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid empty ClickHouse type descriptor")
	}
	return chtype.Parse(typ.SQL())
}
func FromAST[T any](node ast.Expr, _ chtype.TypeDesc) Expr[T] { return Expr[T]{node} }
func errExpr[T any](err error, typ chtype.TypeDesc) Expr[T]   { return Expr[T]{ast.ErrNode(err, typ)} }
func errBool(err error) Bool                                  { return Bool{ast.ErrNode(err, boolDesc)} }
func activeBool(b Bool) bool                                  { return b.n != nil && b.n.Flags&flagBoolOmitted == 0 }
func maybeNullable(d chtype.TypeDesc, wrap bool) chtype.TypeDesc {
	if wrap {
		return ast.WrapNullableDesc(d)
	}
	return d
}
func (e Expr[T]) exprTypeMarker(T)          {}
func (e Expr[T]) selectItemMarker()         {}
func (e Expr[T]) ExprAST() ast.Expr         { return e.n }
func (e Expr[T]) TypeDesc() chtype.TypeDesc { return e.n.TypeDesc() }
func (e Expr[T]) AliasName() string {
	if e.n != nil && e.n.Kind == ast.KindAlias {
		return e.n.Name
	}
	return ""
}
func (e Expr[T]) ResultName() string {
	if e.n == nil {
		return ""
	}
	switch e.n.Kind {
	case ast.KindCol, ast.KindAliasRef, ast.KindScalarCTE, ast.KindAlias:
		return e.n.Name
	case ast.KindLiftedNull:
		if e.n.Left != nil && e.n.Left.Kind == ast.KindCol {
			return e.n.Left.Name
		}
	}
	return ""
}

// BindInfo extracts the optional relation qualifier and result column name for
// row-mapper binding without exposing internal AST node kinds to execution layers.
func BindInfo(col AnyExpr) (source, column string) {
	if col == nil {
		return "", ""
	}
	if a := col.AliasName(); a != "" {
		return "", a
	}
	if n := col.ExprAST(); n != nil {
		switch n.Kind {
		case ast.KindCol:
			return n.ColSourceName(), n.Name
		case ast.KindScalarCTE, ast.KindAliasRef, ast.KindAlias:
			return "", n.Name
		case ast.KindLiftedNull:
			if n.Left != nil && n.Left.Kind == ast.KindCol {
				return n.Left.ColSourceName(), n.Left.Name
			}
		}
	}
	if rn, ok := col.(interface{ ResultName() string }); ok {
		return "", rn.ResultName()
	}
	if cn, ok := col.(interface{ ColumnName() string }); ok {
		return "", cn.ColumnName()
	}
	return "", ""
}

func (e Expr[T]) As(alias string) Expr[T] {
	inner := e.n
	if inner != nil && inner.Kind == ast.KindAlias {
		inner = inner.Left
	}
	return Expr[T]{ast.AliasNode(inner, alias)}
}
func (e Expr[T]) cmpVal(op string, v T) Bool {
	return binaryBool(e.n, op, ast.ParamNode(e.TypeDesc(), v))
}
func (e Expr[T]) cmpEx(op string, o AnyExpr) Bool { return binaryBool(e.n, op, o.ExprAST()) }
func (e Expr[T]) Eq(v T) Bool                     { return e.cmpVal("=", v) }
func (e Expr[T]) Neq(v T) Bool                    { return e.cmpVal("!=", v) }
func (e Expr[T]) Gt(v T) Bool                     { return e.cmpVal(">", v) }
func (e Expr[T]) Gte(v T) Bool                    { return e.cmpVal(">=", v) }
func (e Expr[T]) Lt(v T) Bool                     { return e.cmpVal("<", v) }
func (e Expr[T]) Lte(v T) Bool                    { return e.cmpVal("<=", v) }
func (e Expr[T]) EqExpr(other TypedExpr[T]) Bool  { return e.cmpEx("=", other) }
func (e Expr[T]) NeqExpr(other TypedExpr[T]) Bool { return e.cmpEx("!=", other) }
func (e Expr[T]) GtExpr(other TypedExpr[T]) Bool  { return e.cmpEx(">", other) }
func (e Expr[T]) GteExpr(other TypedExpr[T]) Bool { return e.cmpEx(">=", other) }
func (e Expr[T]) LtExpr(other TypedExpr[T]) Bool  { return e.cmpEx("<", other) }
func (e Expr[T]) LteExpr(other TypedExpr[T]) Bool { return e.cmpEx("<=", other) }
func (e Expr[T]) inValues(op string, empty Bool, vals []T) Bool {
	if len(vals) == 0 {
		return empty
	}
	arrDesc, err := chtype.Parse("Array(" + chtype.UnwrapStorage(e.TypeDesc()).Format() + ")")
	if err != nil {
		return errBool(fmt.Errorf("expr.%s: %w", op, err))
	}
	return binaryBool(e.n, op, ast.ParamNode(arrDesc, vals))
}
func (e Expr[T]) inSub(q ast.QueryNode, not, global bool) Bool {
	if e.n == nil {
		return errBool(fmt.Errorf("expr.InSubquery: nil target expression"))
	}
	arity := 1
	if e.n.Kind == ast.KindTuple {
		if items, ok := e.n.Val.([]ast.Expr); ok && len(items) > 0 {
			arity = len(items)
		}
	}
	return Bool{ast.InSubqueryNode(e.n, q, not, global, arity)}
}
func (e Expr[T]) In(vals ...T) Bool                        { return e.inValues("IN", False(), vals) }
func (e Expr[T]) NotIn(vals ...T) Bool                     { return e.inValues("NOT IN", True(), vals) }
func (e Expr[T]) InSubquery(q ast.QueryNode) Bool          { return e.inSub(q, false, false) }
func (e Expr[T]) NotInSubquery(q ast.QueryNode) Bool       { return e.inSub(q, true, false) }
func (e Expr[T]) GlobalInSubquery(q ast.QueryNode) Bool    { return e.inSub(q, false, true) }
func (e Expr[T]) GlobalNotInSubquery(q ast.QueryNode) Bool { return e.inSub(q, true, true) }
func (e Expr[T]) Between(low, high T) Bool {
	td := e.TypeDesc()
	bounds := ast.BinaryNode(ast.ParamNode(td, low), "AND", ast.ParamNode(td, high), false, boolDesc)
	return Bool{ast.BinaryNode(e.n, "BETWEEN", bounds, true, boolDesc)}
}
func (e Expr[T]) BetweenExpr(low, high TypedExpr[T]) Bool {
	if low == nil || high == nil || low.ExprAST() == nil || high.ExprAST() == nil {
		return errBool(fmt.Errorf("expr.BetweenExpr: low and high expressions required"))
	}
	bounds := ast.BinaryNode(low.ExprAST(), "AND", high.ExprAST(), false, boolDesc)
	return Bool{ast.BinaryNode(e.n, "BETWEEN", bounds, true, boolDesc)}
}
func (e Expr[T]) IsNull() Bool    { return Bool{ast.UnaryNode("IS NULL", e.n, true, boolDesc)} }
func (e Expr[T]) IsNotNull() Bool { return Bool{ast.UnaryNode("IS NOT NULL", e.n, true, boolDesc)} }
func (e Expr[T]) Asc() Order      { return Order{ast.OrderNode{Expr: e.n}} }
func (e Expr[T]) Desc() Order     { return Order{ast.OrderNode{Expr: e.n, Desc: true}} }
func (e Expr[T]) Cast[U any](typ cktype.Type[U]) Expr[U] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[U](err, d)
	}
	return Expr[U]{ast.CastNode(e.n, d)}
}

func BoolFromAST(node ast.Expr) Bool { return Bool{node} }
func (b Bool) exprTypeMarker(bool)   {}
func (b Bool) selectItemMarker()     {}
func (b Bool) ExprAST() ast.Expr {
	if b.n == omittedBoolNode {
		return nil
	}
	return b.n
}
func (b Bool) TypeDesc() chtype.TypeDesc  { return boolDesc }
func (b Bool) AliasName() string          { return "" }
func (b Bool) IsOmitted() bool            { return b.n == omittedBoolNode }
func (b Bool) IsTainted() bool            { return b.n != nil && b.n.Flags&flagBoolTainted != 0 }
func (b Bool) As(alias string) Expr[bool] { return Expr[bool]{ast.AliasNode(b.ExprAST(), alias)} }
func (b Bool) And(others ...Bool) Bool    { return combineLogic("AND", &b, others) }
func (b Bool) Or(others ...Bool) Bool     { return combineLogic("OR", &b, others) }
func (b Bool) Not() Bool                  { return Not(b) }
func binaryBool(l ast.Expr, op string, r ast.Expr) Bool {
	return Bool{ast.BinaryNode(l, op, r, false, boolDesc)}
}
func withTaint(n *ast.Node, tainted bool) Bool {
	if !tainted || n == nil || n.Flags&flagBoolTainted != 0 {
		return Bool{n}
	}
	cp := *n
	cp.Flags |= flagBoolTainted
	return Bool{&cp}
}
func True() Bool             { return Bool{trueNode} }
func False() Bool            { return Bool{falseNode} }
func Omitted() Bool          { return Bool{omittedBoolNode} }
func And(preds ...Bool) Bool { return combineLogic("AND", nil, preds) }
func Or(preds ...Bool) Bool  { return combineLogic("OR", nil, preds) }
func Not(pred Bool) Bool {
	if !activeBool(pred) {
		return Omitted()
	}
	return withTaint(ast.UnaryNode("NOT", pred.n, false, boolDesc), pred.IsTainted())
}
func combineLogic(op string, first *Bool, rest []Bool) Bool {
	var buf [4]ast.Expr
	items, tainted := buf[:0], false
	add := func(p Bool) {
		if !activeBool(p) {
			tainted = true
			return
		}
		tainted = tainted || p.IsTainted()
		items = append(items, p.n)
	}
	if first != nil {
		add(*first)
	}
	for _, p := range rest {
		add(p)
	}
	switch len(items) {
	case 0:
		return Omitted()
	case 1:
		return withTaint(items[0], tainted)
	case 2:
		return withTaint(ast.LogicNode(op, items), tainted)
	default:
		return withTaint(ast.LogicNode(op, slices.Clone(items)), tainted)
	}
}
func Opt[T any](ptr *T, fn func(T) Bool) Bool {
	if ptr == nil || fn == nil {
		return Omitted()
	}
	return fn(*ptr)
}
func When(cond bool, fn func() Bool) Bool {
	if !cond || fn == nil {
		return Omitted()
	}
	return fn()
}

func (o Order) OrderAST() ast.OrderNode   { return o.node }
func (o Order) NullsFirst() Order         { o.node.Nulls = "FIRST"; return o }
func (o Order) NullsLast() Order          { o.node.Nulls = "LAST"; return o }
func (o Order) Collate(coll string) Order { o.node.Collate = coll; return o }

// WithFill appends ClickHouse's ORDER BY ... WITH FILL [FROM ...] [TO ...] [STEP ...]
// gap-filling modifier. Any of from, to, or step may be nil to omit that bound.
func (o Order) WithFill(from, to, step AnyExpr) Order {
	fs := &ast.FillSpec{}
	if from != nil {
		fs.From = from.ExprAST()
	}
	if to != nil {
		fs.To = to.ExprAST()
	}
	if step != nil {
		fs.Step = step.ExprAST()
	}
	o.node.Fill = fs
	return o
}

// FillAs builds an INTERPOLATE item (col AS fillExpr) for use with Query.Interpolate.
func FillAs[T any](col TypedExpr[T], fill TypedExpr[T]) Expr[T] {
	if col == nil || fill == nil || fill.ExprAST() == nil {
		return errExpr[T](fmt.Errorf("expr.FillAs: column and fill expression required"), chtype.TypeDesc{})
	}
	_, name := BindInfo(col)
	if name == "" {
		return errExpr[T](fmt.Errorf("expr.FillAs: column must have a name or alias"), col.TypeDesc())
	}
	return Expr[T]{ast.BinaryNode(ast.AliasRefNode(name, col.TypeDesc()), "AS", fill.ExprAST(), false, fill.TypeDesc())}
}

func Lit[T any](typ cktype.Type[T], val T) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[T](err, d)
	}
	return Expr[T]{ast.LitNode(d, val)}
}
func Param[T any](typ cktype.Type[T], val T) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[T](err, d)
	}
	return Expr[T]{ast.ParamNode(d, val)}
}
func Interval(n int64, unit cktype.IntervalUnit) Expr[cktype.Interval] {
	return Expr[cktype.Interval]{ast.IntervalNode(n, unit)}
}
func Tuple(items ...AnyExpr) Expr[any] {
	nodes := make([]ast.Expr, len(items))
	for i, it := range items {
		nodes[i] = it.ExprAST()
	}
	return Expr[any]{ast.TupleNode(nodes)}
}
func Call[T any](name string, retType cktype.Type[T], args ...AnyExpr) Expr[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return errExpr[T](err, d)
	}
	nodes, err := validateCallArgs(name, args)
	if err != nil {
		return errExpr[T](err, d)
	}
	return Expr[T]{ast.FuncNode(name, nodes, d, 0, nil)}
}
func CallBool(name string, args ...AnyExpr) Bool {
	nodes, err := validateCallArgs(name, args)
	if err != nil {
		return errBool(err)
	}
	return Bool{ast.FuncNode(name, nodes, boolDesc, 0, nil)}
}

// Exists compiles an EXISTS (SELECT ...) predicate.
func Exists(q ast.QueryNode) Bool { return Bool{ast.ExistsNode(q, false)} }

// NotExists compiles a NOT EXISTS (SELECT ...) predicate.
func NotExists(q ast.QueryNode) Bool { return Bool{ast.ExistsNode(q, true)} }

// ScalarSubquery compiles a single-column scalar subquery (SELECT ...) typed as T.
func ScalarSubquery[T any](typ cktype.Type[T], q ast.QueryNode) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[T](err, d)
	}
	return Expr[T]{ast.ScalarSubqueryNode(q, d)}
}

// StarExcept compiles ClickHouse's `* EXCEPT (col1, col2, ...)` column exclusion
// projection for use inside Query.Select (combinable with extra computed items).
func StarExcept(cols ...AnyExpr) SelectItem {
	if len(cols) == 0 {
		return errExpr[any](fmt.Errorf("expr.StarExcept: at least one column is required"), chtype.TypeDesc{})
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		if c == nil {
			return errExpr[any](fmt.Errorf("expr.StarExcept: nil column at index %d", i), chtype.TypeDesc{})
		}
		_, nm := BindInfo(c)
		if nm == "" {
			return errExpr[any](fmt.Errorf("expr.StarExcept: expression at index %d has no column name", i), chtype.TypeDesc{})
		}
		names[i] = nm
	}
	return Expr[any]{ast.StarExceptNode(names)}
}

// CaseExpr builds a typed multi-branch conditional expression compiled to
// ClickHouse's native multiIf(c1, v1, c2, v2, ..., elseVal).
type CaseExpr[T any] struct {
	Expr[T]
	conds []ast.Expr
	vals  []ast.Expr
	def   ast.Expr
	ret   chtype.TypeDesc
	err   error
}

// Case begins a typed conditional expression with fallback elseExpr.
func Case[T any](elseExpr TypedExpr[T]) CaseExpr[T] {
	if elseExpr == nil || elseExpr.ExprAST() == nil {
		e := fmt.Errorf("expr.Case: else expression is required")
		return CaseExpr[T]{Expr: errExpr[T](e, chtype.TypeDesc{}), err: e}
	}
	ret := elseExpr.TypeDesc()
	return CaseExpr[T]{Expr: Expr[T]{elseExpr.ExprAST()}, def: elseExpr.ExprAST(), ret: ret}
}

// When appends a conditional branch. Omitted predicates (expr.Omitted()) are skipped.
func (c CaseExpr[T]) When(cond Bool, thenExpr TypedExpr[T]) CaseExpr[T] {
	if c.err != nil {
		return c
	}
	if cond.IsOmitted() {
		return c
	}
	if cond.ExprAST() == nil || thenExpr == nil || thenExpr.ExprAST() == nil {
		c.err = fmt.Errorf("expr.Case.When: non-nil condition and value required")
		c.Expr = errExpr[T](c.err, c.ret)
		return c
	}
	c.conds = append(slices.Clip(c.conds), cond.ExprAST())
	c.vals = append(slices.Clip(c.vals), thenExpr.ExprAST())
	if chtype.IsNullable(thenExpr.TypeDesc()) && c.ret.Valid() && !chtype.IsNullable(c.ret) {
		c.ret = ast.WrapNullableDesc(c.ret)
	}
	args := make([]ast.Expr, 0, len(c.conds)*2+1)
	for i := range c.conds {
		args = append(args, c.conds[i], c.vals[i])
	}
	args = append(args, c.def)
	c.Expr = Expr[T]{ast.FuncNode("multiIf", args, c.ret, 0, nil)}
	return c
}
func validateCallArgs(name string, args []AnyExpr) ([]ast.Expr, error) {
	if err := sqllex.ValidateIdentifierRole(name, "function"); err != nil {
		return nil, err
	}
	nodes := make([]ast.Expr, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return nil, fmt.Errorf("expr.Call(%q): arg %d nil", name, i)
		}
		nodes[i] = a.ExprAST()
	}
	return nodes, nil
}
func (l Lambda) ExprAST() ast.Expr         { return l.n }
func (l Lambda) TypeDesc() chtype.TypeDesc { return l.n.TypeDesc() }
func (l Lambda) AliasName() string         { return "" }
func buildLambda(params []string, body AnyExpr, err error) Lambda {
	if err != nil {
		return Lambda{ast.ErrNode(err, chtype.TypeDesc{})}
	}
	for i, p := range params {
		if e := sqllex.ValidateIdentifierRole(p, "lambda parameter"); e != nil {
			return Lambda{ast.ErrNode(e, chtype.TypeDesc{})}
		}
		if slices.Contains(params[:i], p) {
			return Lambda{ast.ErrNode(fmt.Errorf("expr.Lambda: duplicate parameter %q", p), chtype.TypeDesc{})}
		}
	}
	if body == nil || body.ExprAST() == nil {
		return Lambda{ast.ErrNode(fmt.Errorf("expr.Lambda: empty body"), chtype.TypeDesc{})}
	}
	return Lambda{ast.LambdaNode(params, body.ExprAST())}
}
func Lambda1[A any, R AnyExpr](p1 string, t1 cktype.Type[A], fn func(Expr[A]) R) Lambda {
	d1, err := parseTypeDesc(t1)
	if err != nil || fn == nil {
		if err == nil {
			err = fmt.Errorf("expr.Lambda1: nil callback")
		}
		return buildLambda(nil, nil, err)
	}
	return buildLambda([]string{p1}, fn(Expr[A]{ast.LambdaParamNode(p1, d1)}), nil)
}
func Lambda2[A, B any, R AnyExpr](p1 string, t1 cktype.Type[A], p2 string, t2 cktype.Type[B], fn func(Expr[A], Expr[B]) R) Lambda {
	d1, e1 := parseTypeDesc(t1)
	d2, e2 := parseTypeDesc(t2)
	if e1 != nil || e2 != nil || fn == nil {
		err := e1
		if err == nil {
			err = e2
		}
		if err == nil {
			err = fmt.Errorf("expr.Lambda2: nil callback")
		}
		return buildLambda(nil, nil, err)
	}
	return buildLambda([]string{p1, p2}, fn(Expr[A]{ast.LambdaParamNode(p1, d1)}, Expr[B]{ast.LambdaParamNode(p2, d2)}), nil)
}
func Lambda3[A, B, C any, R AnyExpr](p1 string, t1 cktype.Type[A], p2 string, t2 cktype.Type[B], p3 string, t3 cktype.Type[C], fn func(Expr[A], Expr[B], Expr[C]) R) Lambda {
	d1, e1 := parseTypeDesc(t1)
	d2, e2 := parseTypeDesc(t2)
	d3, e3 := parseTypeDesc(t3)
	if e1 != nil || e2 != nil || e3 != nil || fn == nil {
		err := e1
		if err == nil {
			err = e2
		}
		if err == nil {
			err = e3
		}
		if err == nil {
			err = fmt.Errorf("expr.Lambda3: nil callback")
		}
		return buildLambda(nil, nil, err)
	}
	return buildLambda([]string{p1, p2, p3}, fn(Expr[A]{ast.LambdaParamNode(p1, d1)}, Expr[B]{ast.LambdaParamNode(p2, d2)}, Expr[C]{ast.LambdaParamNode(p3, d3)}), nil)
}
