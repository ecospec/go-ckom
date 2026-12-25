package expr

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

var sumDecimal38 [39]chtype.TypeDesc

func init() {
	for s := range len(sumDecimal38) {
		sumDecimal38[s] = chtype.MustParse("Decimal(38, " + strconv.Itoa(s) + ")")
	}
}

type (
	Agg[T any]    struct{ Expr[T] }
	WindowBound   struct{ node ast.WindowBoundNode }
	WindowSpec    struct{ node ast.WindowSpecNode }
	Window[T any] struct{ Expr[T] }
)

func uAgg[R any](name string, ex AnyExpr, ret chtype.TypeDesc) Agg[R] {
	return Agg[R]{Expr[R]{ast.Func1(name, ex.ExprAST(), ret, 0)}}
}
func (a Agg[T]) isErr() bool { return a.n == nil || a.n.Kind == ast.KindErr }
func (a Agg[T]) rename(suffix string) Agg[T] {
	if a.isErr() {
		return a
	}
	cp := *a.n
	cp.Name += suffix
	return Agg[T]{Expr[T]{&cp}}
}
func (a Agg[T]) If(cond Bool) Agg[T] {
	if a.isErr() || !activeBool(cond) {
		return a
	}
	ex := a.n.FuncExtraCopy()
	ex.Args = append(slices.Clip(ex.Args), cond.ExprAST())
	return Agg[T]{Expr[T]{ast.FuncNode(a.n.Name+"If", nil, a.n.Type, a.n.Flags, &ex)}}
}
func (a Agg[T]) Distinct() Agg[T]  { return a.rename("Distinct") }
func (a Agg[T]) OrDefault() Agg[T] { return a.rename("OrDefault") }
func (a Agg[T]) Filter(cond Bool) Agg[T] {
	if a.isErr() || !activeBool(cond) {
		return a
	}
	ex := a.n.FuncExtraCopy()
	ex.Filter = cond.ExprAST()
	return Agg[T]{Expr[T]{ast.FuncNode(a.n.Name, nil, a.n.Type, a.n.Flags, &ex)}}
}
func (a Agg[T]) OrNull() Window[cktype.Nullable[T]] {
	nd := ast.WrapNullableDesc(a.TypeDesc())
	if a.isErr() {
		return Window[cktype.Nullable[T]]{errExpr[cktype.Nullable[T]](a.n.ErrVal(), nd)}
	}
	cp := *a.n
	cp.Name += "OrNull"
	cp.Type = nd
	return Window[cktype.Nullable[T]]{Expr[cktype.Nullable[T]]{&cp}}
}
func (a Agg[T]) stateExpr(suffix string, cond *Bool) Expr[cktype.AggState[T]] {
	if a.isErr() {
		return errExpr[cktype.AggState[T]](a.n.ErrVal(), chtype.TypeDesc{})
	}
	ex := a.n.FuncExtraCopy()
	aggHead := a.n.Name
	if len(ex.Params) > 0 {
		rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
		rb.RC.UnqualifiedCols = true
		ast.RenderExprList(&rb.RC, &rb.B, ", ", ex.Params)
		pErr, pSQL := rb.RC.Err, rb.B.String()
		ast.ReleaseRender(rb)
		if pErr != nil {
			return errExpr[cktype.AggState[T]](pErr, chtype.TypeDesc{})
		}
		aggHead = a.n.Name + "(" + pSQL + ")"
	}
	parts := append(make([]string, 0, 1+len(ex.Args)), aggHead)
	isIf := strings.HasSuffix(a.n.Name, "If")
	for i, arg := range ex.Args {
		at := arg.TypeDesc()
		if isIf && i == len(ex.Args)-1 {
			at = uint8Desc
		}
		if !at.Valid() {
			return errExpr[cktype.AggState[T]](fmt.Errorf("expr: AggregateFunction(%s) invalid arg type", a.n.Name), chtype.TypeDesc{})
		}
		parts = append(parts, at.Format())
	}
	stDesc, err := chtype.Parse("AggregateFunction(" + strings.Join(parts, ", ") + ")")
	if err != nil {
		return errExpr[cktype.AggState[T]](err, chtype.TypeDesc{})
	}
	if cond != nil {
		ex.Args = append(slices.Clip(ex.Args), cond.ExprAST())
	}
	return Expr[cktype.AggState[T]]{ast.FuncNode(a.n.Name+suffix, nil, stDesc, a.n.Flags, &ex)}
}
func (a Agg[T]) State() Expr[cktype.AggState[T]] { return a.stateExpr("State", nil) }
func (a Agg[T]) StateIf(cond Bool) Expr[cktype.AggState[T]] {
	if !activeBool(cond) {
		return a.State()
	}
	return a.stateExpr("StateIf", &cond)
}
func (a Agg[T]) Over(spec WindowSpec) Window[T]  { return Window[T](a).Over(spec) }
func (a Agg[T]) OverNamed(name string) Window[T] { return Window[T](a).OverNamed(name) }

func widenSumDecimalDesc(d chtype.TypeDesc) chtype.TypeDesc {
	u := chtype.UnwrapValueType(d)
	if u.Kind() != chtype.Decimal || u.Precision() == 0 || u.Precision() >= 38 {
		return d
	}
	if widened, err := decimalDesc(38, u.Scale()); err == nil {
		return maybeNullable(widened, chtype.IsNullable(d))
	}
	return d
}
func Sum[T summableInput](ex TypedExpr[T]) Agg[T] {
	return uAgg[T]("sum", ex, widenSumDecimalDesc(ex.TypeDesc()))
}
func Count() Agg[uint64]                         { return Agg[uint64]{Expr[uint64]{ast.Func0("count", uint64Desc, 0)}} }
func Avg[T Number](ex TypedExpr[T]) Agg[float64] { return uAgg[float64]("avg", ex, float64Desc) }

// AvgOpt compiles avg(x) over a Nullable numeric expression (such as expr.JSONPath),
// preserving ClickHouse's unbiased NULL-skipping Nullable(Float64) result type.
func AvgOpt[T Number](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[float64]] {
	return uAgg[cktype.Nullable[float64]]("avg", ex, ast.WrapNullableDesc(float64Desc))
}
func Min[T orderedInput](ex TypedExpr[T]) Agg[T] { return uAgg[T]("min", ex, ex.TypeDesc()) }
func Max[T orderedInput](ex TypedExpr[T]) Agg[T] { return uAgg[T]("max", ex, ex.TypeDesc()) }
func ArgMax[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T] {
	return Agg[T]{Expr[T]{ast.Func2("argMax", val.ExprAST(), by.ExprAST(), val.TypeDesc(), 0)}}
}
func ArgMin[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T] {
	return Agg[T]{Expr[T]{ast.Func2("argMin", val.ExprAST(), by.ExprAST(), val.TypeDesc(), 0)}}
}
func UniqExact(ex AnyExpr) Agg[uint64]    { return uAgg[uint64]("uniqExact", ex, uint64Desc) }
func UniqCombined(ex AnyExpr) Agg[uint64] { return uAgg[uint64]("uniqCombined", ex, uint64Desc) }

// AggCall constructs a typed aggregate function call (such as retention,
// groupArray, or stddevPop) supporting ClickHouse combinators (.If, .State, .Over).
func AggCall[T any](name string, retType cktype.Type[T], args ...AnyExpr) Agg[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return Agg[T]{errExpr[T](err, d)}
	}
	nodes, err := validateCallArgs(name, args)
	if err != nil {
		return Agg[T]{errExpr[T](err, d)}
	}
	return Agg[T]{Expr[T]{ast.FuncNode(name, nodes, d, 0, nil)}}
}

// AggParam constructs a ClickHouse parametric aggregate function call
// name(params...)(args...) such as windowFunnel, sequenceMatch, quantileExact,
// or topK, supporting ClickHouse combinators (.If, .State, .Over).
func AggParam[T any](name string, retType cktype.Type[T], params []AnyExpr, args ...AnyExpr) Agg[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return Agg[T]{errExpr[T](err, d)}
	}
	if len(params) == 0 {
		return Agg[T]{errExpr[T](fmt.Errorf("expr.AggParam(%q): at least one parameter required", name), d)}
	}
	pNodes, err := validateCallArgs(name, params)
	if err != nil {
		return Agg[T]{errExpr[T](err, d)}
	}
	aNodes, err := validateCallArgs(name, args)
	if err != nil {
		return Agg[T]{errExpr[T](err, d)}
	}
	return Agg[T]{Expr[T]{ast.FuncNode(name, nil, d, 0, &ast.FuncExtra{Params: pNodes, Args: aNodes})}}
}

func mSt[T any](st TypedExpr[cktype.AggState[T]], expectedFunc string) Expr[T] {
	sd := st.TypeDesc()
	aggName, rawParams := sd.AggFunc(), ""
	if open := strings.IndexByte(aggName, '('); open >= 0 && strings.HasSuffix(aggName, ")") {
		aggName, rawParams = aggName[:open], aggName[open+1:len(aggName)-1]
	}
	retDesc := inferMergedType[T](sd, strings.TrimSuffix(aggName, "If"))
	if sd.Kind() != chtype.AggregateFunction || aggName == "" {
		return errExpr[T](fmt.Errorf("expr.Merge: expected AggregateFunction, got %s", sd.Format()), retDesc)
	}
	if expectedFunc != "" && aggName != expectedFunc {
		return errExpr[T](fmt.Errorf("expr.%sMerge: state has %s, expected %q (Code 43)", expectedFunc, sd.Format(), expectedFunc), retDesc)
	}
	if rawParams != "" {
		return Expr[T]{ast.FuncNode(aggName+"Merge", nil, retDesc, 0, &ast.FuncExtra{Params: []ast.Expr{ast.RawTokenNode(rawParams, chtype.TypeDesc{})}, Args: []ast.Expr{st.ExprAST()}})}
	}
	return Expr[T]{ast.Func1(aggName+"Merge", st.ExprAST(), retDesc, 0)}
}
func inferMergedType[T any](sd chtype.TypeDesc, base string) chtype.TypeDesc {
	if base == "count" || base == "uniqExact" || base == "uniqCombined" {
		return uint64Desc
	}
	if args := sd.AggArgs(); len(args) > 0 {
		switch base {
		case "sum", "sumDistinct":
			return widenSumDecimalDesc(args[0])
		case "min", "max", "argMax", "argMin":
			return args[0]
		case "avg":
			if chtype.UnwrapValueType(args[0]).Kind() == chtype.Decimal {
				return args[0]
			}
			return float64Desc
		}
	}
	if k := chtype.GoScalarKind[T](); k != chtype.Invalid {
		if d, err := chtype.Parse(k.String()); err == nil {
			return d
		}
	}
	return stringDesc
}
func Merge[T any](st TypedExpr[cktype.AggState[T]]) Expr[T]         { return mSt(st, "") }
func SumMerge[T Summable](st TypedExpr[cktype.AggState[T]]) Expr[T] { return mSt(st, "sum") }

func UnboundedPreceding() WindowBound {
	return WindowBound{ast.WindowBoundNode{Kind: "UNBOUNDED PRECEDING"}}
}
func CurrentRow() WindowBound { return WindowBound{ast.WindowBoundNode{Kind: "CURRENT ROW"}} }
func UnboundedFollowing() WindowBound {
	return WindowBound{ast.WindowBoundNode{Kind: "UNBOUNDED FOLLOWING"}}
}
func Preceding(n uint64) WindowBound {
	return WindowBound{ast.WindowBoundNode{Kind: "PRECEDING", Offset: ast.LitNode(uint64Desc, n)}}
}
func Following(n uint64) WindowBound {
	return WindowBound{ast.WindowBoundNode{Kind: "FOLLOWING", Offset: ast.LitNode(uint64Desc, n)}}
}

func WindowDef() WindowSpec                      { return WindowSpec{} }
func (w WindowSpec) SpecAST() ast.WindowSpecNode { return w.node }
func (w WindowSpec) Ref(name string) WindowSpec  { w.node.RefName = name; return w }
func (w WindowSpec) PartitionBy(cols ...AnyExpr) WindowSpec {
	w.node.PartitionBy = slices.Clip(w.node.PartitionBy)
	for _, c := range cols {
		w.node.PartitionBy = append(w.node.PartitionBy, c.ExprAST())
	}
	return w
}
func (w WindowSpec) OrderBy(orders ...Order) WindowSpec {
	w.node.OrderBy = slices.Clip(w.node.OrderBy)
	for _, o := range orders {
		w.node.OrderBy = append(w.node.OrderBy, o.OrderAST())
	}
	return w
}
func (w WindowSpec) RowsBetween(start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits, w.node.FrameStart, w.node.FrameEnd = "ROWS", &s, &e
	return w
}

// RangeBetween sets a logical RANGE BETWEEN start AND end window frame
// (ClickHouse accepts non-negative integer offsets such as expr.Preceding(3600)).
func (w WindowSpec) RangeBetween(start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits, w.node.FrameStart, w.node.FrameEnd = "RANGE", &s, &e
	return w
}

func WindowFromAST[T any](node ast.Expr, typ chtype.TypeDesc) Window[T] {
	return Window[T]{FromAST[T](node, typ)}
}
func (w Window[T]) mutate(nullBeh, winName string, winSpec *ast.WindowSpecNode, setWin bool) Window[T] {
	if w.n == nil || w.n.Kind == ast.KindErr {
		return w
	}
	if w.n.Kind == ast.KindFunc {
		ex := w.n.FuncExtraCopy()
		ex.NullBehavior = cmp.Or(nullBeh, ex.NullBehavior)
		if setWin {
			ex.WindowName, ex.WindowSpec = winName, winSpec
		}
		return Window[T]{Expr[T]{ast.FuncNode(w.n.Name, nil, w.n.Type, w.n.Flags, &ex)}}
	}
	var ex ast.OverExtra
	inner := w.n
	if w.n.Kind == ast.KindOver {
		ex, inner = *w.n.Val.(*ast.OverExtra), w.n.Left
	}
	ex.NullBehavior = cmp.Or(nullBeh, ex.NullBehavior)
	if setWin {
		ex.WindowName, ex.WindowSpec = winName, winSpec
	}
	return Window[T]{Expr[T]{ast.OverNode(inner, &ex, w.TypeDesc())}}
}
func (w Window[T]) Over(spec WindowSpec) Window[T] {
	sn := spec.SpecAST()
	return w.mutate("", "", &sn, true)
}
func (w Window[T]) OverNamed(name string) Window[T] { return w.mutate("", name, nil, true) }
func (w Window[T]) IgnoreNulls() Window[T]          { return w.mutate("IGNORE NULLS", "", nil, false) }
func RowNumber() Window[uint64] {
	return Window[uint64]{Expr[uint64]{ast.Func0("row_number", uint64Desc, 0)}}
}
func Rank() Window[uint64] { return Window[uint64]{Expr[uint64]{ast.Func0("rank", uint64Desc, 0)}} }
