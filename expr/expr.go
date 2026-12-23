// Package expr provides immutable typed ClickHouse expressions, predicates,
// kind-constrained functions, composable aggregates, windows, and dynamic filters.
// It has zero dependency on schema, query, networking, database/sql, log/slog, or unsafe.
package expr

import (
	"fmt"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	boolDesc    = chtype.MustParse("Bool")
	uint8Desc   = chtype.MustParse("UInt8")
	uint32Desc  = chtype.MustParse("UInt32")
	uint64Desc  = chtype.MustParse("UInt64")
	int64Desc   = chtype.MustParse("Int64")
	float32Desc = chtype.MustParse("Float32")
	float64Desc = chtype.MustParse("Float64")
	stringDesc  = chtype.MustParse("String")
	dateDesc    = chtype.MustParse("Date")
	jsonDesc    = chtype.MustParse("JSON")
	arrStrDesc  = chtype.MustParse("Array(String)")
	arrU8Desc   = chtype.MustParse("Array(UInt8)")
	arrF32Desc  = chtype.MustParse("Array(Float32)")
	arrF64Desc  = chtype.MustParse("Array(Float64)")
	ipv4Desc    = chtype.MustParse("IPv4")
	ipv6Desc    = chtype.MustParse("IPv6")
)

// Kind constraints restricting domain-specific functions at compile time.

// Signed matches Go signed integer types.
type Signed interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

// Unsigned matches Go unsigned integer types.
type Unsigned interface {
	~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

// Integer matches Go signed/unsigned integers and wide 128/256-bit integers.
type Integer interface {
	Signed | Unsigned | cktype.Int128 | cktype.Int256 | cktype.UInt128 | cktype.UInt256
}

// Float matches Go floating-point types.
type Float interface {
	~float32 | ~float64
}

// Number matches Go integer and floating-point types ONLY (excludes Decimal, string, bool).
type Number interface {
	Integer | Float
}

// Summable matches numeric types and exact ClickHouse Decimal.
type Summable interface {
	Number | cktype.Decimal
}

// Ordered matches ClickHouse types that support total ordering.
type Ordered interface {
	Number | ~string | cktype.Decimal | cktype.Date | cktype.Date32 | cktype.Ticks64 | time.Time | cktype.UUID
}

// Temporal matches ClickHouse date/timestamp types.
type Temporal interface {
	time.Time | cktype.Date | cktype.Date32 | cktype.Ticks64
}

// DecimalLike matches Decimal and 2-state Nullable[Decimal].
type DecimalLike interface {
	cktype.Decimal | cktype.Nullable[cktype.Decimal]
}

// DynamicLike matches ClickHouse Dynamic and Variant columns.
type DynamicLike interface {
	cktype.Dynamic | cktype.Variant
}

// Vector matches ClickHouse dense float array vector column types.
// QBit columns use *Transposed distance functions.
type Vector interface {
	~[]float32 | ~[]float64
}

// AnyExpr is implemented by every readable SQL expression (Expr[T], Agg[T], Window[T],
// Bool, schema.Col[T], schema.ComputedCol[T]) — explicitly NOT by schema.EphemeralCol[T].
type AnyExpr interface {
	ExprAST() ast.Expr
	TypeDesc() chtype.TypeDesc
	AliasName() string
}

// TypedExpr constrains an expression to carry static Go type T.
type TypedExpr[T any] interface {
	AnyExpr
	exprTypeMarker(T)
}

// SelectItem is accepted by query.Select / ReplaceSelect.
type SelectItem interface {
	AnyExpr
	selectItemMarker()
}

// GroupItem is accepted by query.GroupBy (expressions + Rollup/Cube/GroupingSets).
type GroupItem interface {
	AnyExpr
	groupItemMarker()
}

// Filter is a readable alias for Bool predicates used in dynamic filter helpers.
type Filter = Bool

type groupItemBox struct {
	node ast.Expr
}

func (g groupItemBox) ExprAST() ast.Expr         { return g.node }
func (g groupItemBox) TypeDesc() chtype.TypeDesc { return g.node.TypeDesc() }
func (g groupItemBox) AliasName() string         { return "" }
func (g groupItemBox) groupItemMarker()          {}

// NewGroupItem wraps a raw AST grouping modifier (ROLLUP / CUBE / GROUPING SETS).
func NewGroupItem(node ast.Expr) GroupItem { return groupItemBox{node: node} }

func parseTypeDesc(typ cktype.AnyType) (chtype.TypeDesc, error) {
	if typ == nil || !typ.Valid() {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid empty ClickHouse type descriptor")
	}
	return chtype.Parse(typ.SQL())
}

// Expr is the immutable concrete SQL expression carrying Go type T.
// Only universal operations live as methods on Expr[T] (zero domain method pollution).
type Expr[T any] struct {
	node  ast.Expr
	typ   chtype.TypeDesc
	alias string
}

// FromAST wraps an internal AST node in a typed Expr[T].
func FromAST[T any](node ast.Expr, typ chtype.TypeDesc) Expr[T] {
	alias := ""
	if ae, ok := node.(ast.AliasedExpr); ok {
		alias = ae.Alias
	}
	return Expr[T]{node: node, typ: typ, alias: alias}
}

func (e Expr[T]) exprTypeMarker(T)          {}
func (e Expr[T]) selectItemMarker()         {}
func (e Expr[T]) groupItemMarker()          {}
func (e Expr[T]) ExprAST() ast.Expr         { return e.node }
func (e Expr[T]) TypeDesc() chtype.TypeDesc { return e.typ }
func (e Expr[T]) AliasName() string         { return e.alias }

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

// As attaches a SQL projection alias (`expr AS `alias``).
// Context-aware rendering emits the alias automatically in GROUP BY, HAVING,
// QUALIFY, ORDER BY, LIMIT BY, and INTERPOLATE when declared in SELECT — no .Ref() needed.
func (e Expr[T]) As(alias string) Expr[T] {
	inner := e.node
	if ae, ok := inner.(ast.AliasedExpr); ok {
		inner = ae.Inner
	}
	return Expr[T]{
		node:  ast.AliasedExpr{Inner: inner, Alias: alias},
		typ:   e.typ,
		alias: alias,
	}
}

// Bare comparison methods bind a Go value T through the parameterized collector.
func (e Expr[T]) Eq(v T) Bool  { return binaryBool(e.node, "=", ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) Neq(v T) Bool { return binaryBool(e.node, "!=", ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) Gt(v T) Bool  { return binaryBool(e.node, ">", ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) Gte(v T) Bool { return binaryBool(e.node, ">=", ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) Lt(v T) Bool  { return binaryBool(e.node, "<", ast.ParamExpr{Type: e.typ, Value: v}) }
func (e Expr[T]) Lte(v T) Bool { return binaryBool(e.node, "<=", ast.ParamExpr{Type: e.typ, Value: v}) }

// Between emits `expr BETWEEN {lo} AND {hi}`.
func (e Expr[T]) Between(lo, hi T) Bool {
	return Bool{node: ast.BetweenExpr{
		Target: e.node,
		Low:    ast.ParamExpr{Type: e.typ, Value: lo},
		High:   ast.ParamExpr{Type: e.typ, Value: hi},
	}}
}

// *Expr comparison methods compare against another typed expression of the same Go type T.
func (e Expr[T]) EqExpr(other TypedExpr[T]) Bool  { return binaryBool(e.node, "=", other.ExprAST()) }
func (e Expr[T]) NeqExpr(other TypedExpr[T]) Bool { return binaryBool(e.node, "!=", other.ExprAST()) }
func (e Expr[T]) GtExpr(other TypedExpr[T]) Bool  { return binaryBool(e.node, ">", other.ExprAST()) }
func (e Expr[T]) GteExpr(other TypedExpr[T]) Bool { return binaryBool(e.node, ">=", other.ExprAST()) }
func (e Expr[T]) LtExpr(other TypedExpr[T]) Bool  { return binaryBool(e.node, "<", other.ExprAST()) }
func (e Expr[T]) LteExpr(other TypedExpr[T]) Bool { return binaryBool(e.node, "<=", other.ExprAST()) }

// BetweenExpr emits `expr BETWEEN lo AND hi`.
func (e Expr[T]) BetweenExpr(lo, hi TypedExpr[T]) Bool {
	return Bool{node: ast.BetweenExpr{
		Target: e.node,
		Low:    lo.ExprAST(),
		High:   hi.ExprAST(),
	}}
}

func (e Expr[T]) inValues(op string, emptyTrue bool, vals []T) Bool {
	if len(vals) == 0 {
		if emptyTrue {
			return True()
		}
		return False()
	}
	elem := chtype.UnwrapStorage(e.typ)
	arrDesc, err := chtype.Parse("Array(" + elem.Format() + ")")
	if err != nil {
		return Bool{node: ast.ErrExpr{Err: fmt.Errorf("expr.%s: cannot construct Array(%s): %w", op, elem.Format(), err), Type: boolDesc}}
	}
	return binaryBool(e.node, op, ast.ParamExpr{Type: arrDesc, Value: vals})
}

// Variadic membership operators binding a single ClickHouse Array(T) parameter.
func (e Expr[T]) In(vals ...T) Bool          { return e.inValues("IN", false, vals) }
func (e Expr[T]) NotIn(vals ...T) Bool       { return e.inValues("NOT IN", true, vals) }
func (e Expr[T]) GlobalIn(vals ...T) Bool    { return e.inValues("GLOBAL IN", false, vals) }
func (e Expr[T]) GlobalNotIn(vals ...T) Bool { return e.inValues("GLOBAL NOT IN", true, vals) }

func (e Expr[T]) subqueryArity() int {
	if tup, ok := e.node.(ast.TupleExpr); ok && len(tup.Items) > 0 {
		return len(tup.Items)
	}
	return 1
}

// Subquery membership operators validating projection count against LHS arity at compile time.
func (e Expr[T]) InSubquery(q ast.QueryNode) Bool {
	return Bool{node: ast.InSubqueryExpr{Target: e.node, Subquery: q, Arity: e.subqueryArity()}}
}

func (e Expr[T]) NotInSubquery(q ast.QueryNode) Bool {
	return Bool{node: ast.InSubqueryExpr{Target: e.node, Subquery: q, Not: true, Arity: e.subqueryArity()}}
}

func (e Expr[T]) GlobalInSubquery(q ast.QueryNode) Bool {
	return Bool{node: ast.InSubqueryExpr{Target: e.node, Subquery: q, Global: true, Arity: e.subqueryArity()}}
}

func (e Expr[T]) GlobalNotInSubquery(q ast.QueryNode) Bool {
	return Bool{node: ast.InSubqueryExpr{Target: e.node, Subquery: q, Global: true, Not: true, Arity: e.subqueryArity()}}
}

// Null checks (also act as null barriers for outer-join AST validation).
func (e Expr[T]) IsNull() Bool {
	return Bool{node: ast.UnaryExpr{Op: "IS NULL", Inner: e.node, Suffix: true, Type: boolDesc}}
}

func (e Expr[T]) IsNotNull() Bool {
	return Bool{node: ast.UnaryExpr{Op: "IS NOT NULL", Inner: e.node, Suffix: true, Type: boolDesc}}
}

// Ordering items.
func (e Expr[T]) Asc() Order  { return Order{node: ast.OrderNode{Expr: e.node, Desc: false}} }
func (e Expr[T]) Desc() Order { return Order{node: ast.OrderNode{Expr: e.node, Desc: true}} }

// Cast uses a Go 1.27 concrete generic method to cast Expr[T] -> Expr[U].
func (e Expr[T]) Cast[U any](typ cktype.Type[U]) Expr[U] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[U](ast.ErrExpr{Err: err}, d)
	}
	return FromAST[U](ast.CastExpr{Inner: e.node, Target: d}, d)
}

// TryCast emits ClickHouse `accurateCastOrNull(expr, 'Type')` returning 2-state Expr[cktype.Nullable[U]].
func (e Expr[T]) TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[cktype.Nullable[U]](ast.ErrExpr{Err: err}, d)
	}
	nd := ast.WrapNullableDesc(d)
	return FromAST[cktype.Nullable[U]](ast.CastExpr{Inner: e.node, Target: d, Try: true}, nd)
}

// Bool is an immutable boolean SQL predicate supporting fluent .And/.Or/.Not
// and optional-filter taint propagation for mutation safety.
type Bool struct {
	node    ast.Expr
	omitted bool
	tainted bool
}

// BoolFromAST wraps an AST boolean predicate.
func BoolFromAST(node ast.Expr) Bool { return Bool{node: node} }

func (b Bool) exprTypeMarker(bool)       {}
func (b Bool) selectItemMarker()         {}
func (b Bool) groupItemMarker()          {}
func (b Bool) ExprAST() ast.Expr         { return b.node }
func (b Bool) TypeDesc() chtype.TypeDesc { return boolDesc }
func (b Bool) AliasName() string         { return "" }

// IsOmitted reports whether this predicate was dynamically omitted (e.g., nil Opt).
func (b Bool) IsOmitted() bool { return b.omitted }

// IsTainted reports whether this predicate or any of its composed children had an
// omitted optional branch (rejected by ckadmin delete/update guards).
func (b Bool) IsTainted() bool { return b.tainted }

// As converts the boolean expression into a selectable aliased Expr[bool].
func (b Bool) As(alias string) Expr[bool] {
	return FromAST[bool](b.node, boolDesc).As(alias)
}

// And composes b AND others..., dropping omitted branches while propagating taint.
func (b Bool) And(others ...Bool) Bool {
	all := make([]Bool, 0, 1+len(others))
	all = append(all, b)
	all = append(all, others...)
	return And(all...)
}

// Or composes b OR others..., dropping omitted branches while propagating taint.
func (b Bool) Or(others ...Bool) Bool {
	all := make([]Bool, 0, 1+len(others))
	all = append(all, b)
	all = append(all, others...)
	return Or(all...)
}

// Not negates b, preserving omission and taint.
func (b Bool) Not() Bool { return Not(b) }

func binaryBool(l ast.Expr, op string, r ast.Expr) Bool {
	return Bool{node: ast.BinaryExpr{Left: l, Op: op, Right: r, Type: boolDesc}}
}

// True emits constant boolean `1 = 1`.
func True() Bool {
	return Bool{node: ast.BinaryExpr{
		Left:  ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)},
		Op:    "=",
		Right: ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)},
		Type:  boolDesc,
	}}
}

// False emits constant fail-closed predicate `0 = 1`.
func False() Bool {
	return Bool{node: ast.BinaryExpr{
		Left:  ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)},
		Op:    "=",
		Right: ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)},
		Type:  boolDesc,
	}}
}

// Omitted returns an omitted, tainted predicate ignored by SELECT WHERE and rejected by ckadmin.
func Omitted() Bool { return Bool{omitted: true, tainted: true} }

// And combines predicates with AND, dropping omitted branches and propagating taint.
func And(preds ...Bool) Bool { return combineLogic("AND", preds) }

// Or combines predicates with OR, dropping omitted branches and propagating taint.
func Or(preds ...Bool) Bool { return combineLogic("OR", preds) }

// Not negates pred while preserving omission and taint.
func Not(pred Bool) Bool {
	if pred.omitted || pred.node == nil {
		return Bool{omitted: true, tainted: true}
	}
	return Bool{
		node:    ast.UnaryExpr{Op: "NOT", Inner: pred.node, Type: boolDesc},
		tainted: pred.tainted,
	}
}

func combineLogic(op string, preds []Bool) Bool {
	var items []ast.Expr
	tainted := false
	for _, p := range preds {
		if p.tainted {
			tainted = true
		}
		if p.omitted || p.node == nil {
			tainted = true
			continue
		}
		items = append(items, p.node)
	}
	if len(items) == 0 {
		return Bool{omitted: true, tainted: true}
	}
	if len(items) == 1 {
		return Bool{node: items[0], tainted: tainted}
	}
	return Bool{node: ast.LogicExpr{Op: op, Items: items}, tainted: tainted}
}

// Opt applies fn(*ptr) if ptr != nil, otherwise returns Omitted() (fail-open UI filter).
func Opt[T any](ptr *T, fn func(T) Bool) Bool {
	if ptr == nil || fn == nil {
		return Omitted()
	}
	return fn(*ptr)
}

// OptSlice applies fn(vals...) if len(vals) > 0, otherwise returns Omitted() (fail-open UI filter).
// Accepts variadic method values directly, e.g. expr.OptSlice(statuses, tbl.Status.In).
func OptSlice[T any](vals []T, fn func(...T) Bool) Bool {
	if len(vals) == 0 || fn == nil {
		return Omitted()
	}
	return fn(vals...)
}

// RequiredSlice applies fn(vals...) if len(vals) > 0, otherwise returns False() (`0 = 1`,
// fail-closed for tenant/RBAC authorization filters — never silently drops!).
// Accepts variadic method values directly, e.g. expr.RequiredSlice(tenants, tbl.TenantID.In).
func RequiredSlice[T any](vals []T, fn func(...T) Bool) Bool {
	if len(vals) == 0 || fn == nil {
		return False()
	}
	return fn(vals...)
}

// When lazily evaluates fn() only when cond is true, preventing nil-pointer
// dereference bugs from eager argument evaluation.
func When(cond bool, fn func() Bool) Bool {
	if !cond || fn == nil {
		return Omitted()
	}
	return fn()
}

// Cursor2 holds a 2-column keyset pagination cursor.
type Cursor2[A, B Ordered] struct {
	First  A
	Second B
}

// KeysetLt2 emits MergeTree primary-key-pruning-safe OR-expanded pagination:
// ((c1 < v1) OR ((c1 = v1) AND (c2 < v2))).
func KeysetLt2[A, B Ordered](c1 TypedExpr[A], v1 A, c2 TypedExpr[B], v2 B) Bool {
	e1 := FromAST[A](c1.ExprAST(), c1.TypeDesc())
	e2 := FromAST[B](c2.ExprAST(), c2.TypeDesc())
	return e1.Lt(v1).Or(e1.Eq(v1).And(e2.Lt(v2)))
}

// KeysetGt2 emits MergeTree primary-key-pruning-safe OR-expanded pagination:
// ((c1 > v1) OR ((c1 = v1) AND (c2 > v2))).
func KeysetGt2[A, B Ordered](c1 TypedExpr[A], v1 A, c2 TypedExpr[B], v2 B) Bool {
	e1 := FromAST[A](c1.ExprAST(), c1.TypeDesc())
	e2 := FromAST[B](c2.ExprAST(), c2.TypeDesc())
	return e1.Gt(v1).Or(e1.Eq(v1).And(e2.Gt(v2)))
}

// KeysetCursor emits KeysetLt2 (when desc) or KeysetGt2 (when !desc), or Omitted() if cursor == nil.
func KeysetCursor[A, B Ordered](c1 TypedExpr[A], c2 TypedExpr[B], cursor *Cursor2[A, B], desc bool) Bool {
	if cursor == nil {
		return Omitted()
	}
	if desc {
		return KeysetLt2(c1, cursor.First, c2, cursor.Second)
	}
	return KeysetGt2(c1, cursor.First, c2, cursor.Second)
}

// Order represents one ORDER BY clause item with optional NULLS, COLLATE, and WITH FILL.
type Order struct {
	node ast.OrderNode
}

// OrderAST exposes the internal AST OrderNode.
func (o Order) OrderAST() ast.OrderNode { return o.node }

func (o Order) NullsFirst() Order         { o.node.Nulls = "FIRST"; return o }
func (o Order) NullsLast() Order          { o.node.Nulls = "LAST"; return o }
func (o Order) Collate(coll string) Order { o.node.Collate = coll; return o }

// FillOption configures ClickHouse `WITH FILL [FROM ...] [TO ...] [STEP ...] [STALENESS ...]`.
type FillOption func(*ast.FillNode)

func FillFrom(ex AnyExpr) FillOption      { return func(f *ast.FillNode) { f.From = ex.ExprAST() } }
func FillTo(ex AnyExpr) FillOption        { return func(f *ast.FillNode) { f.To = ex.ExprAST() } }
func FillStep(ex AnyExpr) FillOption      { return func(f *ast.FillNode) { f.Step = ex.ExprAST() } }
func FillStaleness(ex AnyExpr) FillOption { return func(f *ast.FillNode) { f.Staleness = ex.ExprAST() } }

// WithFill attaches ClickHouse `WITH FILL` options to an Order item.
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

// Lit creates an inline SQL literal expression (used for constants, window args, DDL).
func Lit[T any](typ cktype.Type[T], val T) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	return FromAST[T](ast.LiteralExpr{Type: d, Value: val}, d)
}

// TypedLit creates an inline SQL integer literal explicitly typed as typ (`CAST(val AS Type)`),
// preventing ClickHouse width inference mismatches (Code 53) in ArrayFold and RecursiveCTE.
func TypedLit[T Integer](typ cktype.Type[T], val T) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	lit := ast.LiteralExpr{Type: d, Value: val}
	switch chtype.UnwrapValueType(d).Kind() {
	case chtype.Int128, chtype.Int256, chtype.UInt128, chtype.UInt256:
		return FromAST[T](lit, d)
	default:
		return FromAST[T](ast.CastExpr{Inner: lit, Target: d}, d)
	}
}

// Param creates an explicitly parameterized expression `{ckp_N:Type}`.
func Param[T any](typ cktype.Type[T], val T) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	return FromAST[T](ast.ParamExpr{Type: d, Value: val}, d)
}

// Interval creates a ClickHouse `INTERVAL n UNIT` expression.
func Interval(n int64, unit cktype.IntervalUnit) Expr[cktype.Interval] {
	node := ast.IntervalExpr{Value: n, Unit: unit}
	return FromAST[cktype.Interval](node, node.TypeDesc())
}

// Tuple creates a SQL tuple expression `(e1, e2, ...)`.
func Tuple(items ...AnyExpr) Expr[any] {
	nodes := make([]ast.Expr, len(items))
	for i, it := range items {
		nodes[i] = it.ExprAST()
	}
	node := ast.TupleExpr{Items: nodes}
	return FromAST[any](node, node.TypeDesc())
}

// Call invokes any ClickHouse scalar function with a typed return descriptor.
func Call[T any](name string, retType cktype.Type[T], args ...AnyExpr) Expr[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	if err := sqllex.ValidateIdentifierRole(name, "function"); err != nil {
		return FromAST[T](ast.ErrExpr{Err: err, Type: d}, d)
	}
	nodes := make([]ast.Expr, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return FromAST[T](ast.ErrExpr{
				Err:  fmt.Errorf("expr.Call(%q): argument %d is nil or omitted", name, i),
				Type: d,
			}, d)
		}
		nodes[i] = a.ExprAST()
	}
	return FromAST[T](ast.FuncExpr{Name: name, Args: nodes, Type: d}, d)
}

// CallBool invokes any ClickHouse predicate function returning Bool.
func CallBool(name string, args ...AnyExpr) Bool {
	if err := sqllex.ValidateIdentifierRole(name, "function"); err != nil {
		return Bool{node: ast.ErrExpr{Err: err, Type: boolDesc}}
	}
	nodes := make([]ast.Expr, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return Bool{node: ast.ErrExpr{
				Err:  fmt.Errorf("expr.CallBool(%q): argument %d is nil or omitted", name, i),
				Type: boolDesc,
			}}
		}
		nodes[i] = a.ExprAST()
	}
	return Bool{node: ast.FuncExpr{Name: name, Args: nodes, Type: boolDesc}}
}

// Lambda represents a typed ClickHouse lambda expression `(p1, p2) -> body`.
// It implements AnyExpr so lambdas pass directly into Call, AggCall, and cksql.SQL.
type Lambda struct {
	node ast.LambdaExpr
}

// LambdaAST exposes the internal AST LambdaExpr.
func (l Lambda) LambdaAST() ast.LambdaExpr { return l.node }

// ExprAST implements AnyExpr. Returns nil when l is an uninitialized zero Lambda.
func (l Lambda) ExprAST() ast.Expr {
	if l.node.Body == nil {
		return nil
	}
	return l.node
}

// TypeDesc implements AnyExpr.
func (l Lambda) TypeDesc() chtype.TypeDesc {
	if l.node.Body == nil {
		return chtype.TypeDesc{}
	}
	return l.node.TypeDesc()
}

// AliasName implements AnyExpr.
func (l Lambda) AliasName() string { return "" }

// LambdaParam creates a typed unquoted ClickHouse lambda variable (`e`, `t`).
func LambdaParam[T any](name string, typ cktype.Type[T]) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	return FromAST[T](ast.LambdaParamRef{Name: name, Type: d}, d)
}

func lambdaParamName(e AnyExpr) string {
	if lp, ok := e.ExprAST().(ast.LambdaParamRef); ok {
		return lp.Name
	}
	return strings.TrimSpace(e.AliasName())
}

// Lambda1 constructs `p1 -> body`.
func Lambda1[A, R any](p1 TypedExpr[A], body TypedExpr[R]) Lambda {
	return Lambda{node: ast.LambdaExpr{
		Params: []string{lambdaParamName(p1)},
		Body:   body.ExprAST(),
	}}
}

// Lambda2 constructs `(p1, p2) -> body`.
func Lambda2[A, B, R any](p1 TypedExpr[A], p2 TypedExpr[B], body TypedExpr[R]) Lambda {
	return Lambda{node: ast.LambdaExpr{
		Params: []string{lambdaParamName(p1), lambdaParamName(p2)},
		Body:   body.ExprAST(),
	}}
}

// CaseBuilder builds a typed SQL `CASE WHEN ... THEN ... [ELSE ...] END` expression.
type CaseBuilder[T any] struct {
	branches []ast.CaseBranchNode
	elseExpr ast.Expr
	typ      chtype.TypeDesc
	err      error
}

// Case starts a searched CASE expression returning type T.
func Case[T any]() CaseBuilder[T] { return CaseBuilder[T]{} }

func (c CaseBuilder[T]) When(cond Bool, then TypedExpr[T]) CaseBuilder[T] {
	if cond.IsOmitted() || cond.ExprAST() == nil {
		return c
	}
	if then == nil || then.ExprAST() == nil {
		if c.err == nil {
			c.err = fmt.Errorf("expr.Case: THEN expression is nil or omitted")
		}
		return c
	}
	br := append([]ast.CaseBranchNode(nil), c.branches...)
	br = append(br, ast.CaseBranchNode{When: cond.ExprAST(), Then: then.ExprAST()})
	c.branches = br
	if !c.typ.Valid() {
		c.typ = then.TypeDesc()
	}
	return c
}

func (c CaseBuilder[T]) Else(ex TypedExpr[T]) CaseBuilder[T] {
	if ex == nil || ex.ExprAST() == nil {
		if c.err == nil {
			c.err = fmt.Errorf("expr.Case: ELSE expression is nil or omitted")
		}
		return c
	}
	c.elseExpr = ex.ExprAST()
	if !c.typ.Valid() {
		c.typ = ex.TypeDesc()
	}
	return c
}

func (c CaseBuilder[T]) End() Expr[T] {
	if c.err != nil {
		return FromAST[T](ast.ErrExpr{Err: c.err, Type: c.typ}, c.typ)
	}
	if len(c.branches) == 0 {
		if c.elseExpr != nil {
			return FromAST[T](c.elseExpr, c.typ)
		}
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.Case: at least one non-omitted WHEN branch is required"), Type: c.typ}, c.typ)
	}
	retType := c.typ
	if c.elseExpr == nil {
		retType = ast.WrapNullableDesc(c.typ)
	}
	return FromAST[T](ast.CaseExpr{
		Branches: c.branches,
		Else:     c.elseExpr,
		Type:     retType,
	}, retType)
}

// EndNullable finishes the CASE expression as 2-state Expr[cktype.Nullable[T]],
// suitable when ELSE is omitted so unmatched rows yield SQL NULL.
func (c CaseBuilder[T]) EndNullable() Expr[cktype.Nullable[T]] {
	retType := ast.WrapNullableDesc(c.typ)
	if c.err != nil {
		return FromAST[cktype.Nullable[T]](ast.ErrExpr{Err: c.err, Type: retType}, retType)
	}
	if len(c.branches) == 0 {
		if c.elseExpr != nil {
			return FromAST[cktype.Nullable[T]](c.elseExpr, retType)
		}
		return FromAST[cktype.Nullable[T]](ast.ErrExpr{Err: fmt.Errorf("expr.Case: at least one non-omitted WHEN branch is required"), Type: retType}, retType)
	}
	return FromAST[cktype.Nullable[T]](ast.CaseExpr{
		Branches: c.branches,
		Else:     c.elseExpr,
		Type:     retType,
	}, retType)
}
