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

// Agg represents a composable ClickHouse aggregate function embedding Expr[T].
// Its AST FuncExpr lives directly inside Expr.node; only metadata absent from
// FuncExpr (paramStrs, argTypes, err) is carried alongside it.
type Agg[T any] struct {
	Expr[T]
	fn        ast.FuncExpr
	paramStrs []string
	argTypes  []chtype.TypeDesc
	err       error
}
func makeAgg[T any](name string, params []ast.Expr, paramStrs []string, args []ast.Expr, argTypes []chtype.TypeDesc, ret chtype.TypeDesc) Agg[T] {
	fn := ast.FuncExpr{Name: name, Params: params, Args: args, Type: ret}
	return Agg[T]{Expr: FromAST[T](fn, ret), fn: fn, paramStrs: paramStrs, argTypes: argTypes}
}
func uAgg[R any](name string, ex AnyExpr, ret chtype.TypeDesc) Agg[R] { return makeAgg[R](name, nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret) }
func uAggU64(name string, ex AnyExpr) Agg[uint64]                     { return uAgg[uint64](name, ex, uint64Desc) }
func uAggF64(name string, ex AnyExpr) Agg[float64]                    { return uAgg[float64](name, ex, float64Desc) }
func uAggSame[T any](name string, ex TypedExpr[T]) Agg[T]             { return uAgg[T](name, ex, ex.TypeDesc()) }
func uAggOpt[T any](name string, ex AnyExpr) Agg[cktype.Nullable[T]]  { return uAgg[cktype.Nullable[T]](name, ex, ast.WrapNullableDesc(ex.TypeDesc())) }
func bAgg[T any](name string, val, by AnyExpr) Agg[T]                 { return makeAgg[T](name, nil, nil, []ast.Expr{val.ExprAST(), by.ExprAST()}, []chtype.TypeDesc{val.TypeDesc(), by.TypeDesc()}, val.TypeDesc()) }
func makeErrAgg[T any](err error, ret chtype.TypeDesc) Agg[T]         { return Agg[T]{Expr: errExpr[T](err, ret), err: err} }

func (a Agg[T]) withFn(fn ast.FuncExpr) Agg[T] {
	if a.err != nil {
		return a
	}
	a.fn, a.Expr = fn, FromAST[T](fn, fn.Type)
	return a
}
func (a Agg[T]) If(cond Bool) Agg[T] {
	if a.err != nil || !activeBool(cond) {
		return a
	}
	fn := a.fn
	fn.Name += "If"
	fn.Args, a.argTypes = append(slices.Clip(fn.Args), cond.ExprAST()), append(slices.Clip(a.argTypes), uint8Desc)
	return a.withFn(fn)
}
func (a Agg[T]) Distinct() Agg[T]  { fn := a.fn; fn.Name += "Distinct"; return a.withFn(fn) }
func (a Agg[T]) OrDefault() Agg[T] { fn := a.fn; fn.Name += "OrDefault"; return a.withFn(fn) }
func (a Agg[T]) Filter(cond Bool) Agg[T] {
	if a.err != nil || !activeBool(cond) {
		return a
	}
	fn := a.fn
	fn.Filter = cond.ExprAST()
	return a.withFn(fn)
}
func (a Agg[T]) OrNull() Window[cktype.Nullable[T]] {
	nd := ast.WrapNullableDesc(a.typ)
	if a.err != nil {
		return errWin[cktype.Nullable[T]](a.err, nd)
	}
	fn := a.fn
	fn.Name, fn.Type = fn.Name+"OrNull", nd
	return WindowFromAST[cktype.Nullable[T]](fn, nd)
}
func (a Agg[T]) stateExpr(suffix string, cond *Bool) Expr[cktype.AggState[T]] {
	if a.err != nil {
		return errExpr[cktype.AggState[T]](a.err, chtype.TypeDesc{})
	}
	stDesc, err := buildAggStateDesc(a.fn.Name, a.paramStrs, a.argTypes)
	if err != nil {
		return errExpr[cktype.AggState[T]](err, chtype.TypeDesc{})
	}
	fn := a.fn
	fn.Name, fn.Type = fn.Name+suffix, stDesc
	if cond != nil {
		fn.Args = append(slices.Clip(fn.Args), cond.ExprAST())
	}
	return FromAST[cktype.AggState[T]](fn, stDesc)
}
func (a Agg[T]) State() Expr[cktype.AggState[T]] { return a.stateExpr("State", nil) }
func (a Agg[T]) StateIf(cond Bool) Expr[cktype.AggState[T]] {
	if !activeBool(cond) {
		return a.State()
	}
	return a.stateExpr("StateIf", &cond)
}
func (a Agg[T]) toWin(fn ast.FuncExpr) Window[T] {
	if a.err != nil {
		return errWin[T](a.err, a.typ)
	}
	return WindowFromAST[T](fn, a.typ)
}
func (a Agg[T]) Over(spec WindowSpec) Window[T]  { sn := spec.SpecAST(); fn := a.fn; fn.WindowSpec = &sn; return a.toWin(fn) }
func (a Agg[T]) OverNamed(name string) Window[T] { fn := a.fn; fn.WindowName = name; return a.toWin(fn) }

func buildAggStateDesc(aggFunc string, paramStrs []string, argTypes []chtype.TypeDesc) (chtype.TypeDesc, error) {
	head := aggFunc
	if len(paramStrs) > 0 {
		head += "(" + strings.Join(paramStrs, ", ") + ")"
	}
	parts := append(make([]string, 0, 1+len(argTypes)), head)
	for _, at := range argTypes {
		if !at.Valid() {
			return chtype.TypeDesc{}, fmt.Errorf("expr: AggregateFunction(%s) has invalid argument type", aggFunc)
		}
		parts = append(parts, at.Format())
	}
	return chtype.Parse("AggregateFunction(" + strings.Join(parts, ", ") + ")")
}
func arrayOfDesc(elem chtype.TypeDesc) chtype.TypeDesc {
	if base := chtype.UnwrapStorage(elem); base.Valid() {
		d, _ := chtype.Parse("Array(" + base.Format() + ")")
		return d
	}
	return chtype.TypeDesc{}
}
func widenSumDecimalDesc(d chtype.TypeDesc) chtype.TypeDesc {
	u := chtype.UnwrapValueType(d)
	if u.Kind() != chtype.Decimal || u.Precision() == 0 || u.Precision() >= 38 {
		return d
	}
	widened, err := chtype.Parse("Decimal(38, " + strconv.Itoa(int(u.Scale())) + ")")
	if err != nil {
		return d
	}
	return maybeNullable(widened, chtype.IsNullable(d))
}

// Aggregate constructors.
func buildAggCall[T any](caller, name string, retType cktype.Type[T], params, args []AnyExpr) Agg[T] {
	fn, argTypes, d, err := validatedCall(caller, "aggregate function", name, retType, chtype.TypeDesc{}, args)
	if err != nil {
		return makeErrAgg[T](err, d)
	}
	var pNodes []ast.Expr
	var pStrs []string
	if len(params) > 0 {
		if pNodes, _, err = collectASTArgs(caller, name, params); err != nil {
			return makeErrAgg[T](err, d)
		}
		pStrs = make([]string, len(pNodes))
		rc, b := ast.NewRenderContext(ast.ParamInlineLiteral, ""), strings.Builder{}
		for i, pn := range pNodes {
			b.Reset()
			pn.Render(rc, &b)
			if rc.Err != nil {
				return makeErrAgg[T](fmt.Errorf("%s(%q): parameter %d: %w", caller, name, i, rc.Err), d)
			}
			pStrs[i] = b.String()
		}
	}
	return makeAgg[T](name, pNodes, pStrs, fn.Args, argTypes, d)
}
func AggCall[T any](name string, retType cktype.Type[T], args ...AnyExpr) Agg[T]                       { return buildAggCall("expr.AggCall", name, retType, nil, args) }
func ParametricAgg[T any](name string, retType cktype.Type[T], params []AnyExpr, args ...AnyExpr) Agg[T] { return buildAggCall("expr.ParametricAgg", name, retType, params, args) }

func Sum[T Summable](ex TypedExpr[T]) Agg[T]                                          { return uAgg[T]("sum", ex, widenSumDecimalDesc(ex.TypeDesc())) }
func SumInt64[T Signed](ex TypedExpr[T]) Agg[int64]                                   { return uAgg[int64]("sum", ex, int64Desc) }
func SumUInt64[T Unsigned](ex TypedExpr[T]) Agg[uint64]                               { return uAggU64("sum", ex) }
func SumFloat64[T Float](ex TypedExpr[T]) Agg[float64]                                { return uAggF64("sum", ex) }
func SumOpt[T Summable](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]]     { return uAgg[cktype.Nullable[T]]("sum", ex, ast.WrapNullableDesc(widenSumDecimalDesc(chtype.UnwrapValueType(ex.TypeDesc())))) }
func SumArray[T Summable](arr TypedExpr[[]T]) Agg[T]                                  { return uAgg[T]("sumArray", arr, widenSumDecimalDesc(chtype.UnwrapValueType(arr.TypeDesc()).Elem())) }
func Count() Agg[uint64]                                                              { return makeAgg[uint64]("count", nil, nil, nil, nil, uint64Desc) }
func CountCol(ex AnyExpr) Agg[uint64]                                                 { return uAggU64("count", ex) }
func Avg[T Number](ex TypedExpr[T]) Agg[float64]                                      { return uAggF64("avg", ex) }
func AvgDecimal[T DecimalLike](ex TypedExpr[T]) Agg[cktype.Decimal]                   { return uAgg[cktype.Decimal]("avg", ex, chtype.UnwrapValueType(ex.TypeDesc())) }
func AvgOpt[T Number](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[float64]] { return uAgg[cktype.Nullable[float64]]("avg", ex, ast.WrapNullableDesc(float64Desc)) }
func Min[T Ordered](ex TypedExpr[T]) Agg[T]                                           { return uAggSame("min", ex) }
func Max[T Ordered](ex TypedExpr[T]) Agg[T]                                           { return uAggSame("max", ex) }
func MinOpt[T Ordered](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]]      { return uAggOpt[T]("min", ex) }
func MaxOpt[T Ordered](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]]      { return uAggOpt[T]("max", ex) }
func ArgMax[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T]               { return bAgg[T]("argMax", val, by) }
func ArgMin[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T]               { return bAgg[T]("argMin", val, by) }
func UniqExact(ex AnyExpr) Agg[uint64]                                                { return uAggU64("uniqExact", ex) }
func UniqCombined(ex AnyExpr) Agg[uint64]                                             { return uAggU64("uniqCombined", ex) }
func StddevPop[T Number](ex TypedExpr[T]) Agg[float64]                                { return uAggF64("stddevPop", ex) }
func StddevSamp[T Number](ex TypedExpr[T]) Agg[float64]                               { return uAggF64("stddevSamp", ex) }
func VarPop[T Number](ex TypedExpr[T]) Agg[float64]                                   { return uAggF64("varPop", ex) }
func VarSamp[T Number](ex TypedExpr[T]) Agg[float64]                                  { return uAggF64("varSamp", ex) }

func quantileAgg[R any](fnName string, levels []float64, args []ast.Expr, argTypes []chtype.TypeDesc, ret chtype.TypeDesc) Agg[R] {
	if len(levels) == 0 {
		return makeErrAgg[R](fmt.Errorf("expr.%s: at least one quantile level is required", fnName), ret)
	}
	params, pStrs := make([]ast.Expr, len(levels)), make([]string, len(levels))
	for i, lv := range levels {
		if !(lv >= 0 && lv <= 1) {
			return makeErrAgg[R](fmt.Errorf("expr.%s: level %v out of range [0, 1]", fnName, lv), ret)
		}
		s, err := chtype.FormatSQLLiteral(float64Desc, lv)
		if err != nil {
			return makeErrAgg[R](err, ret)
		}
		params[i], pStrs[i] = ast.LiteralExpr{Type: float64Desc, Value: lv}, s
	}
	return makeAgg[R](fnName, params, pStrs, args, argTypes, ret)
}
func qU[R any](fn string, ex AnyExpr, ret chtype.TypeDesc, lvs ...float64) Agg[R] { return quantileAgg[R](fn, lvs, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret) }
func qF64(fn string, ex AnyExpr, lv float64) Agg[float64]                         { return qU[float64](fn, ex, float64Desc, lv) }

func Quantile[T Number](level float64, ex TypedExpr[T]) Agg[float64]                                              { return qF64("quantile", ex, level) }
func Quantiles[T Number](levels []float64, ex TypedExpr[T]) Agg[[]float64]                                        { return qU[[]float64]("quantiles", ex, arrF64Desc, levels...) }
func QuantileExact[T Number](level float64, ex TypedExpr[T]) Agg[T]                                               { return qU[T]("quantileExact", ex, ex.TypeDesc(), level) }
func QuantilesExact[T Number](levels []float64, ex TypedExpr[T]) Agg[[]T]                                         { return qU[[]T]("quantilesExact", ex, arrayOfDesc(ex.TypeDesc()), levels...) }
func QuantileExactInclusive[T Number](level float64, ex TypedExpr[T]) Agg[float64]                                { return qF64("quantileExactInclusive", ex, level) }
func QuantileExactExclusive[T Number](level float64, ex TypedExpr[T]) Agg[float64]                                { return qF64("quantileExactExclusive", ex, level) }
func QuantileTDigest[T Number](level float64, ex TypedExpr[T]) Agg[float32]                                       { return qU[float32]("quantileTDigest", ex, float32Desc, level) }
func QuantilesTDigest[T Number](levels []float64, ex TypedExpr[T]) Agg[[]float32]                                 { return qU[[]float32]("quantilesTDigest", ex, arrF32Desc, levels...) }
func QuantileExactWeighted[T Number, W Integer](level float64, ex TypedExpr[T], weight TypedExpr[W]) Agg[float64] { return quantileAgg[float64]("quantileExactWeighted", []float64{level}, []ast.Expr{ex.ExprAST(), weight.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc(), weight.TypeDesc()}, float64Desc) }

func collectBoolArgs(caller string, prefix []ast.Expr, prefixTypes []chtype.TypeDesc, conds []Bool) ([]ast.Expr, []chtype.TypeDesc, error) {
	args, argTypes := make([]ast.Expr, len(prefix)+len(conds)), make([]chtype.TypeDesc, len(prefixTypes)+len(conds))
	copy(args, prefix)
	copy(argTypes, prefixTypes)
	for i, c := range conds {
		if !activeBool(c) {
			return nil, nil, fmt.Errorf("%s: condition %d is nil or omitted", caller, i)
		}
		args[len(prefix)+i], argTypes[len(prefixTypes)+i] = c.ExprAST(), uint8Desc
	}
	return args, argTypes, nil
}
func Retention(conds ...Bool) Agg[[]uint8] {
	if len(conds) == 0 || len(conds) > 32 {
		return makeErrAgg[[]uint8](fmt.Errorf("expr.Retention: requires 1..32 conditions, got %d", len(conds)), arrU8Desc)
	}
	args, argTypes, err := collectBoolArgs("expr.Retention", nil, nil, conds)
	if err != nil {
		return makeErrAgg[[]uint8](err, arrU8Desc)
	}
	return makeAgg[[]uint8]("retention", nil, nil, args, argTypes, arrU8Desc)
}
func topK[T any](name string, k uint64, ex, weight AnyExpr) Agg[[]T] {
	ret := arrayOfDesc(ex.TypeDesc())
	if k == 0 {
		return makeErrAgg[[]T](fmt.Errorf("expr.%s: k must be > 0", name), ret)
	}
	args, argTypes := []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}
	if weight != nil {
		args, argTypes = append(args, weight.ExprAST()), append(argTypes, weight.TypeDesc())
	}
	return makeAgg[[]T](name, []ast.Expr{ast.LiteralExpr{Type: uint64Desc, Value: k}}, []string{strconv.FormatUint(k, 10)}, args, argTypes, ret)
}
func TopK[T any](k uint64, ex TypedExpr[T]) Agg[[]T]                                      { return topK[T]("topK", k, ex, nil) }
func TopKWeighted[T any, W Integer](k uint64, ex TypedExpr[T], weight TypedExpr[W]) Agg[[]T] { return topK[T]("topKWeighted", k, ex, weight) }
type FunnelMode string
const (
	FunnelStrict              FunnelMode = "strict"
	FunnelStrictOrder         FunnelMode = "strict_order"
	FunnelStrictIncrease      FunnelMode = "strict_increase"
	FunnelStrictDeduplication FunnelMode = "strict_deduplication"
	FunnelStrictOnce          FunnelMode = "strict_once"
	FunnelAllowReentry        FunnelMode = "allow_reentry"
)
type FunnelAgg struct {
	Agg[uint8]
	windowSec uint64
}
func WindowFunnel[T Temporal](windowSec uint64, ts TypedExpr[T], conds ...Bool) FunnelAgg {
	if ts == nil || ts.ExprAST() == nil || len(conds) == 0 {
		return FunnelAgg{Agg: makeErrAgg[uint8](fmt.Errorf("expr.WindowFunnel: timestamp and at least one condition are required"), uint8Desc), windowSec: windowSec}
	}
	args, argTypes, err := collectBoolArgs("expr.WindowFunnel", []ast.Expr{ts.ExprAST()}, []chtype.TypeDesc{ts.TypeDesc()}, conds)
	if err != nil {
		return FunnelAgg{Agg: makeErrAgg[uint8](err, uint8Desc), windowSec: windowSec}
	}
	agg := makeAgg[uint8]("windowFunnel", []ast.Expr{ast.LiteralExpr{Type: uint64Desc, Value: windowSec}}, []string{strconv.FormatUint(windowSec, 10)}, args, argTypes, uint8Desc)
	return FunnelAgg{Agg: agg, windowSec: windowSec}
}
func (f FunnelAgg) Modes(modes ...FunnelMode) FunnelAgg {
	if f.err != nil {
		return f
	}
	params, pStrs := make([]ast.Expr, 1+len(modes)), make([]string, 1+len(modes))
	params[0], pStrs[0] = ast.LiteralExpr{Type: uint64Desc, Value: f.windowSec}, strconv.FormatUint(f.windowSec, 10)
	for i, m := range modes {
		params[i+1], pStrs[i+1] = ast.LiteralExpr{Type: stringDesc, Value: string(m)}, ast.QuoteString(string(m))
	}
	fn := f.fn
	fn.Params, f.paramStrs = params, pStrs
	f.Agg = f.withFn(fn)
	return f
}

// Aggregate state merge functions with fail-fast ClickHouse Code 43 validation.
var fixedMergeDesc = map[string]chtype.TypeDesc{
	"count": uint64Desc, "uniqExact": uint64Desc, "uniqCombined": uint64Desc, "retention": arrU8Desc, "windowFunnel": uint8Desc,
	"quantileTDigest": float32Desc, "quantilesTDigest": arrF32Desc, "quantiles": arrF64Desc, "quantile": float64Desc,
	"quantileExactInclusive": float64Desc, "quantileExactExclusive": float64Desc, "quantileExactWeighted": float64Desc,
	"stddevPop": float64Desc, "stddevSamp": float64Desc, "varPop": float64Desc, "varSamp": float64Desc,
}
func mSt[T any](st TypedExpr[cktype.AggState[T]], expectedFunc string) Expr[T] {
	sd := st.TypeDesc()
	aggName, rawParams := sd.AggFunc(), ""
	if open := strings.IndexByte(aggName, '('); open >= 0 && strings.HasSuffix(aggName, ")") {
		aggName, rawParams = aggName[:open], aggName[open+1:len(aggName)-1]
	}
	retDesc := inferMergedType[T](sd, aggName)
	if sd.Kind() != chtype.AggregateFunction || aggName == "" {
		return errExpr[T](fmt.Errorf("expr.Merge: argument has type %s, expected AggregateFunction(...)", sd.Format()), retDesc)
	}
	if expectedFunc != "" && aggName != expectedFunc {
		return errExpr[T](fmt.Errorf("expr.%sMerge: state has %s (AggFunc=%q), expected %q — ClickHouse Code 43 mismatch", expectedFunc, sd.Format(), aggName, expectedFunc), retDesc)
	}
	var params []ast.Expr
	if rawParams != "" {
		params = []ast.Expr{ast.RawTokenExpr{Token: rawParams}}
	}
	return FromAST[T](ast.FuncExpr{Name: aggName + "Merge", Params: params, Args: []ast.Expr{st.ExprAST()}, Type: retDesc}, retDesc)
}
func inferMergedType[T any](sd chtype.TypeDesc, aggName string) chtype.TypeDesc {
	base := strings.TrimSuffix(aggName, "If")
	if d, ok := fixedMergeDesc[base]; ok {
		return d
	}
	if args := sd.AggArgs(); len(args) > 0 {
		switch base {
		case "sum", "sumDistinct":
			return widenSumDecimalDesc(args[0])
		case "min", "max", "argMax", "argMin", "quantileExact":
			return args[0]
		case "sumArray":
			if el := chtype.UnwrapValueType(args[0]).Elem(); el.Valid() {
				return widenSumDecimalDesc(el)
			}
		case "avg":
			if chtype.UnwrapValueType(args[0]).Kind() == chtype.Decimal {
				return args[0]
			}
			return float64Desc
		case "quantilesExact", "topK", "topKWeighted":
			if arr := arrayOfDesc(args[0]); arr.Valid() {
				return arr
			}
		}
	}
	if k := chtype.GoScalarKind[T](); k != chtype.Invalid {
		if d, err := chtype.Parse(k.String()); err == nil {
			return d
		}
	}
	return stringDesc
}
func Merge[T any](st TypedExpr[cktype.AggState[T]]) Expr[T]                     { return mSt(st, "") }
func SumMerge[T Summable](st TypedExpr[cktype.AggState[T]]) Expr[T]             { return mSt(st, "sum") }
func SumIfMerge[T Summable](st TypedExpr[cktype.AggState[T]]) Expr[T]           { return mSt(st, "sumIf") }
func ArgMaxMerge[T any](st TypedExpr[cktype.AggState[T]]) Expr[T]               { return mSt(st, "argMax") }
func QuantileTDigestMerge(st TypedExpr[cktype.AggState[float32]]) Expr[float32] { return mSt(st, "quantileTDigest") }

// Window types & specifications.

type WindowBound struct{ node ast.WindowBoundNode }
func wb(kind string, off ast.Expr) WindowBound                     { return WindowBound{ast.WindowBoundNode{Kind: kind, Offset: off}} }
func wbNum(kind string, n uint64) WindowBound                      { return wb(kind, ast.LiteralExpr{Type: uint64Desc, Value: n}) }
func wbIV(kind string, n int64, u cktype.IntervalUnit) WindowBound { return wb(kind, ast.IntervalExpr{Value: n, Unit: u}) }
func UnboundedPreceding() WindowBound                              { return wb("UNBOUNDED PRECEDING", nil) }
func CurrentRow() WindowBound                                      { return wb("CURRENT ROW", nil) }
func UnboundedFollowing() WindowBound                              { return wb("UNBOUNDED FOLLOWING", nil) }
func Preceding(n uint64) WindowBound                               { return wbNum("PRECEDING", n) }
func Following(n uint64) WindowBound                               { return wbNum("FOLLOWING", n) }
func PrecedingInterval(n int64, u cktype.IntervalUnit) WindowBound { return wbIV("PRECEDING", n, u) }
func FollowingInterval(n int64, u cktype.IntervalUnit) WindowBound { return wbIV("FOLLOWING", n, u) }
type WindowSpec struct{ node ast.WindowSpecNode }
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
func (w WindowSpec) setFrame(units string, start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits, w.node.FrameStart, w.node.FrameEnd = units, &s, &e
	return w
}
func (w WindowSpec) RowsBetween(start, end WindowBound) WindowSpec   { return w.setFrame("ROWS", start, end) }
func (w WindowSpec) RangeBetween(start, end WindowBound) WindowSpec  { return w.setFrame("RANGE", start, end) }
func (w WindowSpec) GroupsBetween(start, end WindowBound) WindowSpec { return w.setFrame("GROUPS", start, end) }

// Window represents a typed SQL window function call embedding Expr[T].
type Window[T any] struct{ Expr[T] }
func WindowFromAST[T any](node ast.Expr, typ chtype.TypeDesc) Window[T]         { return Window[T]{Expr: FromAST[T](node, typ)} }
func errWin[T any](err error, d chtype.TypeDesc) Window[T]                      { return WindowFromAST[T](ast.ErrExpr{Err: err, Type: d}, d) }
func winFn[T any](name string, ret chtype.TypeDesc, args ...ast.Expr) Window[T] { return WindowFromAST[T](ast.FuncExpr{Name: name, Args: args, Type: ret}, ret) }
func win1[T any](name string, ex TypedExpr[T]) Window[T]                        { return winFn[T](name, ex.TypeDesc(), ex.ExprAST()) }
func (w Window[T]) mutate(nullBeh, winName string, winSpec *ast.WindowSpecNode, setWin bool) Window[T] {
	if _, isErr := w.node.(ast.ErrExpr); isErr {
		return w
	}
	patch := func(nb, wn *string, ws **ast.WindowSpecNode) {
		*nb = cmp.Or(nullBeh, *nb)
		if setWin {
			*wn, *ws = winName, winSpec
		}
	}
	if fn, ok := w.node.(ast.FuncExpr); ok {
		patch(&fn.NullBehavior, &fn.WindowName, &fn.WindowSpec)
		return WindowFromAST[T](fn, w.typ)
	}
	ov, ok := w.node.(ast.OverExpr)
	if !ok {
		ov = ast.OverExpr{Inner: w.node, Type: w.typ}
	}
	patch(&ov.NullBehavior, &ov.WindowName, &ov.WindowSpec)
	return WindowFromAST[T](ov, w.typ)
}
func (w Window[T]) Over(spec WindowSpec) Window[T]  { sn := spec.SpecAST(); return w.mutate("", "", &sn, true) }
func (w Window[T]) OverNamed(name string) Window[T] { return w.mutate("", name, nil, true) }
func (w Window[T]) IgnoreNulls() Window[T]          { return w.mutate("IGNORE NULLS", "", nil, false) }
func (w Window[T]) RespectNulls() Window[T]         { return w.mutate("RESPECT NULLS", "", nil, false) }
func WindowCall[T any](name string, retType cktype.Type[T], args ...AnyExpr) Window[T] {
	fn, _, d, err := validatedCall("expr.WindowCall", "window function", name, retType, chtype.TypeDesc{}, args)
	if err != nil {
		return errWin[T](err, d)
	}
	return WindowFromAST[T](fn, d)
}
func RowNumber() Window[uint64]                   { return winFn[uint64]("row_number", uint64Desc) }
func Rank() Window[uint64]                        { return winFn[uint64]("rank", uint64Desc) }
func DenseRank() Window[uint64]                   { return winFn[uint64]("dense_rank", uint64Desc) }
func FirstValue[T any](ex TypedExpr[T]) Window[T] { return win1("first_value", ex) }
func LastValue[T any](ex TypedExpr[T]) Window[T]  { return win1("last_value", ex) }
func lagLead[T any](name string, ex TypedExpr[T], offset []int) Window[T] {
	if len(offset) > 1 {
		return errWin[T](fmt.Errorf("expr.%s: accepts at most 1 offset, got %d", name, len(offset)), ex.TypeDesc())
	}
	args := []ast.Expr{ex.ExprAST()}
	if len(offset) == 1 {
		args = append(args, ast.LiteralExpr{Type: int64Desc, Value: int64(offset[0])})
	}
	return winFn[T](name, ex.TypeDesc(), args...)
}
func lagLeadDef[T any](name string, ex TypedExpr[T], offset int, def TypedExpr[T]) Window[T] { return winFn[T](name, ex.TypeDesc(), ex.ExprAST(), ast.LiteralExpr{Type: int64Desc, Value: int64(offset)}, def.ExprAST()) }
func LagInFrame[T any](ex TypedExpr[T], offset ...int) Window[T]                             { return lagLead("lagInFrame", ex, offset) }
func LeadInFrame[T any](ex TypedExpr[T], offset ...int) Window[T]                            { return lagLead("leadInFrame", ex, offset) }
func LagInFrameDefault[T any](ex TypedExpr[T], offset int, def TypedExpr[T]) Window[T]         { return lagLeadDef("lagInFrame", ex, offset, def) }
func LeadInFrameDefault[T any](ex TypedExpr[T], offset int, def TypedExpr[T]) Window[T]        { return lagLeadDef("leadInFrame", ex, offset, def) }
func winNth[T any](caller, fn string, n uint64, ret chtype.TypeDesc, extra ...ast.Expr) Window[T] {
	if n == 0 {
		return errWin[T](fmt.Errorf("%s: n must be >= 1", caller), ret)
	}
	return winFn[T](fn, ret, append(extra, ast.LiteralExpr{Type: uint64Desc, Value: n})...)
}
func NthValue[T any](ex TypedExpr[T], n uint64) Window[T] { return winNth[T]("expr.NthValue", "nth_value", n, ex.TypeDesc(), ex.ExprAST()) }
func Ntile(n uint64) Window[uint64]                       { return winNth[uint64]("expr.Ntile", "ntile", n, uint64Desc) }
