package expr

import (
	"fmt"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// Agg represents a composable ClickHouse aggregate function embedding Expr[T]
// so `.As()`, `.Gt()`, `.Desc()`, etc. work seamlessly alongside combinators
// (`.If()`, `.Distinct()`, `.OrDefault()`, `.OrNull()`, `.Filter()`, `.State()`, `.StateIf()`, `.Over()`, `.OverNamed()`).
type Agg[T any] struct {
	Expr[T]
	funcName  string
	params    []ast.Expr
	paramStrs []string
	args      []ast.Expr
	argTypes  []chtype.TypeDesc
	filter    ast.Expr
	retType   chtype.TypeDesc
	err       error
}

func makeAgg[T any](name string, params []ast.Expr, paramStrs []string, args []ast.Expr, argTypes []chtype.TypeDesc, ret chtype.TypeDesc) Agg[T] {
	node := ast.FuncExpr{
		Name:   name,
		Params: append([]ast.Expr(nil), params...),
		Args:   append([]ast.Expr(nil), args...),
		Type:   ret,
	}
	return Agg[T]{
		Expr:      FromAST[T](node, ret),
		funcName:  name,
		params:    append([]ast.Expr(nil), params...),
		paramStrs: append([]string(nil), paramStrs...),
		args:      append([]ast.Expr(nil), args...),
		argTypes:  append([]chtype.TypeDesc(nil), argTypes...),
		retType:   ret,
	}
}

func makeErrAgg[T any](err error, ret chtype.TypeDesc) Agg[T] {
	return Agg[T]{
		Expr:    FromAST[T](ast.ErrExpr{Err: err, Type: ret}, ret),
		retType: ret,
		err:     err,
	}
}

func (a Agg[T]) rebuild() Agg[T] {
	if a.err != nil {
		a.Expr = FromAST[T](ast.ErrExpr{Err: a.err, Type: a.retType}, a.retType)
		return a
	}
	node := ast.FuncExpr{
		Name:   a.funcName,
		Params: append([]ast.Expr(nil), a.params...),
		Args:   append([]ast.Expr(nil), a.args...),
		Filter: a.filter,
		Type:   a.retType,
	}
	a.Expr = FromAST[T](node, a.retType)
	return a
}

// If appends the ClickHouse `-If` combinator (`sumIf`, `countIf`, `avgIf`, `quantileTDigestIf`, ...).
func (a Agg[T]) If(cond Bool) Agg[T] {
	if cond.IsOmitted() || cond.ExprAST() == nil {
		return a
	}
	a.funcName += "If"
	a.args = append(append([]ast.Expr(nil), a.args...), cond.ExprAST())
	a.argTypes = append(append([]chtype.TypeDesc(nil), a.argTypes...), uint8Desc)
	return a.rebuild()
}

// Distinct appends the ClickHouse `-Distinct` combinator.
func (a Agg[T]) Distinct() Agg[T] {
	a.funcName += "Distinct"
	return a.rebuild()
}

// OrDefault appends the ClickHouse `-OrDefault` combinator.
func (a Agg[T]) OrDefault() Agg[T] {
	a.funcName += "OrDefault"
	return a.rebuild()
}

// OrNull appends the ClickHouse `-OrNull` combinator returning Window[cktype.Nullable[T]]
// (embedding Expr[cktype.Nullable[T]], so both projection ops and `.Over(...)` work seamlessly).
func (a Agg[T]) OrNull() Window[cktype.Nullable[T]] {
	nd := ast.WrapNullableDesc(a.retType)
	if a.err != nil {
		return WindowFromAST[cktype.Nullable[T]](ast.ErrExpr{Err: a.err, Type: nd}, nd)
	}
	node := ast.FuncExpr{
		Name:   a.funcName + "OrNull",
		Params: append([]ast.Expr(nil), a.params...),
		Args:   append([]ast.Expr(nil), a.args...),
		Filter: a.filter,
		Type:   nd,
	}
	return WindowFromAST[cktype.Nullable[T]](node, nd)
}

// Filter attaches SQL standard `FILTER (WHERE cond)`.
func (a Agg[T]) Filter(cond Bool) Agg[T] {
	if cond.IsOmitted() || cond.ExprAST() == nil {
		return a
	}
	a.filter = cond.ExprAST()
	return a.rebuild()
}

// State appends the `-State` combinator (`<func>State`), preserving the exact
// pre-State AggFunc name (e.g., "sum" or "sumIf") in TypeDesc so downstream
// Merge / SumMerge / SumIfMerge and InsertInto(...).FromSelect(...) catch
// ClickHouse Code 43 mismatches fail-fast.
func (a Agg[T]) State() Expr[cktype.AggState[T]] {
	if a.err != nil {
		return FromAST[cktype.AggState[T]](ast.ErrExpr{Err: a.err}, chtype.TypeDesc{})
	}
	stDesc, err := buildAggStateDesc(a.funcName, a.paramStrs, a.argTypes)
	if err != nil {
		return FromAST[cktype.AggState[T]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	node := ast.FuncExpr{
		Name:   a.funcName + "State",
		Params: append([]ast.Expr(nil), a.params...),
		Args:   append([]ast.Expr(nil), a.args...),
		Filter: a.filter,
		Type:   stDesc,
	}
	return FromAST[cktype.AggState[T]](node, stDesc)
}

// StateIf appends the ClickHouse `-StateIf` combinator (`sumStateIf(x, cond)`),
// which produces AggregateFunction(sum, T) mergeable via `sumMerge` (avoiding Code 43).
func (a Agg[T]) StateIf(cond Bool) Expr[cktype.AggState[T]] {
	if a.err != nil {
		return FromAST[cktype.AggState[T]](ast.ErrExpr{Err: a.err}, chtype.TypeDesc{})
	}
	if cond.IsOmitted() || cond.ExprAST() == nil {
		return a.State()
	}
	// ClickHouse semantics: `sumStateIf(x, cond)` yields `AggregateFunction(sum, T)`,
	// NOT `AggregateFunction(sumIf, T, UInt8)`.
	stDesc, err := buildAggStateDesc(a.funcName, a.paramStrs, a.argTypes)
	if err != nil {
		return FromAST[cktype.AggState[T]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	args := append(append([]ast.Expr(nil), a.args...), cond.ExprAST())
	node := ast.FuncExpr{
		Name:   a.funcName + "StateIf",
		Params: append([]ast.Expr(nil), a.params...),
		Args:   args,
		Filter: a.filter,
		Type:   stDesc,
	}
	return FromAST[cktype.AggState[T]](node, stDesc)
}

// Over applies an inline window specification to this aggregate function.
func (a Agg[T]) Over(spec WindowSpec) Window[T] {
	if a.err != nil {
		return WindowFromAST[T](ast.ErrExpr{Err: a.err, Type: a.retType}, a.retType)
	}
	sn := spec.SpecAST()
	node := ast.FuncExpr{
		Name:       a.funcName,
		Params:     append([]ast.Expr(nil), a.params...),
		Args:       append([]ast.Expr(nil), a.args...),
		Filter:     a.filter,
		WindowSpec: &sn,
		Type:       a.retType,
	}
	return WindowFromAST[T](node, a.retType)
}

// OverNamed applies a named WINDOW clause to this aggregate function.
func (a Agg[T]) OverNamed(name string) Window[T] {
	if a.err != nil {
		return WindowFromAST[T](ast.ErrExpr{Err: a.err, Type: a.retType}, a.retType)
	}
	node := ast.FuncExpr{
		Name:       a.funcName,
		Params:     append([]ast.Expr(nil), a.params...),
		Args:       append([]ast.Expr(nil), a.args...),
		Filter:     a.filter,
		WindowName: name,
		Type:       a.retType,
	}
	return WindowFromAST[T](node, a.retType)
}

func buildAggStateDesc(aggFunc string, paramStrs []string, argTypes []chtype.TypeDesc) (chtype.TypeDesc, error) {
	head := aggFunc
	if len(paramStrs) > 0 {
		head = fmt.Sprintf("%s(%s)", aggFunc, strings.Join(paramStrs, ", "))
	}
	parts := make([]string, 0, 1+len(argTypes))
	parts = append(parts, head)
	for _, at := range argTypes {
		if !at.Valid() {
			return chtype.TypeDesc{}, fmt.Errorf("expr: AggregateFunction(%s) has invalid argument type", head)
		}
		parts = append(parts, at.Format())
	}
	return chtype.Parse(fmt.Sprintf("AggregateFunction(%s)", strings.Join(parts, ", ")))
}

func arrayOfDesc(elem chtype.TypeDesc) chtype.TypeDesc {
	base := chtype.UnwrapStorage(elem)
	if !base.Valid() {
		return chtype.TypeDesc{}
	}
	d, err := chtype.Parse("Array(" + base.Format() + ")")
	if err != nil {
		return chtype.TypeDesc{}
	}
	return d
}

func widenSumDecimalDesc(d chtype.TypeDesc) chtype.TypeDesc {
	u := chtype.UnwrapValueType(d)
	if u.Kind() != chtype.Decimal {
		return d
	}
	p := u.Precision()
	if p == 0 || p >= 38 {
		return d
	}
	widened, err := chtype.Parse(fmt.Sprintf("Decimal(38, %d)", u.Scale()))
	if err != nil {
		return d
	}
	if chtype.IsNullable(d) {
		return ast.WrapNullableDesc(widened)
	}
	return widened
}

// Aggregate constructors.

// AggCall invokes any ClickHouse aggregate function with a typed return descriptor
// so combinators (.If, .Distinct, .State, .Over, etc.) remain available.
func AggCall[T any](name string, retType cktype.Type[T], args ...AnyExpr) Agg[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return makeErrAgg[T](err, d)
	}
	if err := sqllex.ValidateIdentifierRole(name, "aggregate function"); err != nil {
		return makeErrAgg[T](err, d)
	}
	nodes := make([]ast.Expr, len(args))
	argTypes := make([]chtype.TypeDesc, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return makeErrAgg[T](fmt.Errorf("expr.AggCall(%q): argument %d is nil or omitted", name, i), d)
		}
		nodes[i] = a.ExprAST()
		argTypes[i] = a.TypeDesc()
	}
	return makeAgg[T](name, nil, nil, nodes, argTypes, d)
}

// ParametricAgg invokes any ClickHouse parametric aggregate function `name(params...)(args...)`.
func ParametricAgg[T any](name string, retType cktype.Type[T], params []AnyExpr, args ...AnyExpr) Agg[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return makeErrAgg[T](err, d)
	}
	if err := sqllex.ValidateIdentifierRole(name, "aggregate function"); err != nil {
		return makeErrAgg[T](err, d)
	}
	pNodes := make([]ast.Expr, len(params))
	pStrs := make([]string, len(params))
	for i, p := range params {
		if p == nil || p.ExprAST() == nil {
			return makeErrAgg[T](fmt.Errorf("expr.ParametricAgg(%q): parameter %d is nil or omitted", name, i), d)
		}
		pNodes[i] = p.ExprAST()
		rc := ast.NewRenderContext(ast.ParamInlineLiteral, "")
		var b strings.Builder
		pNodes[i].Render(rc, &b)
		if rc.Err != nil {
			return makeErrAgg[T](fmt.Errorf("expr.ParametricAgg(%q): parameter %d: %w", name, i, rc.Err), d)
		}
		pStrs[i] = b.String()
	}
	aNodes := make([]ast.Expr, len(args))
	argTypes := make([]chtype.TypeDesc, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return makeErrAgg[T](fmt.Errorf("expr.ParametricAgg(%q): argument %d is nil or omitted", name, i), d)
		}
		aNodes[i] = a.ExprAST()
		argTypes[i] = a.TypeDesc()
	}
	return makeAgg[T](name, pNodes, pStrs, aNodes, argTypes, d)
}

// Sum works uniformly over Go numeric types AND exact cktype.Decimal.
// Decimal precision below 38 is widened to Decimal(38, scale) matching ClickHouse's sum(Decimal) result.
func Sum[T Summable](ex TypedExpr[T]) Agg[T] {
	return makeAgg[T]("sum", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, widenSumDecimalDesc(ex.TypeDesc()))
}

// SumInt64 emits `sum(ex)` typed as Int64 (matching ClickHouse signed integer sum widening).
func SumInt64[T Signed](ex TypedExpr[T]) Agg[int64] {
	return makeAgg[int64]("sum", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, int64Desc)
}

// SumUInt64 emits `sum(ex)` typed as UInt64 (matching ClickHouse unsigned integer sum widening).
func SumUInt64[T Unsigned](ex TypedExpr[T]) Agg[uint64] {
	return makeAgg[uint64]("sum", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, uint64Desc)
}

// SumFloat64 emits `sum(ex)` typed as Float64 (matching ClickHouse float sum widening).
func SumFloat64[T Float](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("sum", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

// SumOpt emits `sum(ex)` over a 2-state Nullable[T] summable expression.
func SumOpt[T Summable](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]] {
	ret := ast.WrapNullableDesc(widenSumDecimalDesc(chtype.UnwrapValueType(ex.TypeDesc())))
	return makeAgg[cktype.Nullable[T]]("sum", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret)
}

// SumArray emits ClickHouse `sumArray(arr)` over an Array(T) column of summable elements.
func SumArray[T Summable](arr TypedExpr[[]T]) Agg[T] {
	elemDesc := widenSumDecimalDesc(chtype.UnwrapValueType(arr.TypeDesc()).Elem())
	return makeAgg[T]("sumArray", nil, nil, []ast.Expr{arr.ExprAST()}, []chtype.TypeDesc{arr.TypeDesc()}, elemDesc)
}

// Count emits ClickHouse `count()`. Use `Count().If(cond)` for conditional `countIf(cond)`.
func Count() Agg[uint64] {
	return makeAgg[uint64]("count", nil, nil, nil, nil, uint64Desc)
}

// CountCol emits ClickHouse `count(ex)`.
func CountCol(ex AnyExpr) Agg[uint64] {
	return makeAgg[uint64]("count", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, uint64Desc)
}

func Avg[T Number](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("avg", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

// AvgDecimal emits ClickHouse `avg(ex)` preserving exact Decimal result type.
func AvgDecimal[T DecimalLike](ex TypedExpr[T]) Agg[cktype.Decimal] {
	ret := chtype.UnwrapValueType(ex.TypeDesc())
	return makeAgg[cktype.Decimal]("avg", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret)
}

// AvgOpt emits `avg(ex)` over a 2-state Nullable[T] numeric expression.
func AvgOpt[T Number](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[float64]] {
	ret := ast.WrapNullableDesc(float64Desc)
	return makeAgg[cktype.Nullable[float64]]("avg", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret)
}

func Min[T Ordered](ex TypedExpr[T]) Agg[T] {
	return makeAgg[T]("min", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ex.TypeDesc())
}

func Max[T Ordered](ex TypedExpr[T]) Agg[T] {
	return makeAgg[T]("max", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ex.TypeDesc())
}

func MinOpt[T Ordered](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]] {
	ret := ast.WrapNullableDesc(ex.TypeDesc())
	return makeAgg[cktype.Nullable[T]]("min", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret)
}

func MaxOpt[T Ordered](ex TypedExpr[cktype.Nullable[T]]) Agg[cktype.Nullable[T]] {
	ret := ast.WrapNullableDesc(ex.TypeDesc())
	return makeAgg[cktype.Nullable[T]]("max", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ret)
}

func ArgMax[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T] {
	return makeAgg[T]("argMax", nil, nil,
		[]ast.Expr{val.ExprAST(), by.ExprAST()},
		[]chtype.TypeDesc{val.TypeDesc(), by.TypeDesc()},
		val.TypeDesc(),
	)
}

func ArgMin[T any, V Ordered](val TypedExpr[T], by TypedExpr[V]) Agg[T] {
	return makeAgg[T]("argMin", nil, nil,
		[]ast.Expr{val.ExprAST(), by.ExprAST()},
		[]chtype.TypeDesc{val.TypeDesc(), by.TypeDesc()},
		val.TypeDesc(),
	)
}

func UniqExact(ex AnyExpr) Agg[uint64] {
	return makeAgg[uint64]("uniqExact", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, uint64Desc)
}

func UniqCombined(ex AnyExpr) Agg[uint64] {
	return makeAgg[uint64]("uniqCombined", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, uint64Desc)
}

func StddevPop[T Number](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("stddevPop", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func StddevSamp[T Number](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("stddevSamp", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func VarPop[T Number](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("varPop", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func VarSamp[T Number](ex TypedExpr[T]) Agg[float64] {
	return makeAgg[float64]("varSamp", nil, nil, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func singleQuantileAgg[R any](fnName string, level float64, args []ast.Expr, argTypes []chtype.TypeDesc, ret chtype.TypeDesc) Agg[R] {
	if !(level >= 0 && level <= 1) {
		return makeErrAgg[R](fmt.Errorf("expr.%s: level %v out of range [0, 1]", fnName, level), ret)
	}
	pLit := ast.LiteralExpr{Type: float64Desc, Value: level}
	pStr, err := chtype.FormatSQLLiteral(float64Desc, level)
	if err != nil {
		return makeErrAgg[R](err, ret)
	}
	return makeAgg[R](fnName, []ast.Expr{pLit}, []string{pStr}, args, argTypes, ret)
}

func multiQuantileAgg[R any](fnName string, levels []float64, args []ast.Expr, argTypes []chtype.TypeDesc, ret chtype.TypeDesc) Agg[R] {
	if len(levels) == 0 {
		return makeErrAgg[R](fmt.Errorf("expr.%s: at least one quantile level is required", fnName), ret)
	}
	params := make([]ast.Expr, len(levels))
	pStrs := make([]string, len(levels))
	for i, lv := range levels {
		if !(lv >= 0 && lv <= 1) {
			return makeErrAgg[R](fmt.Errorf("expr.%s: level %v out of range [0, 1]", fnName, lv), ret)
		}
		params[i] = ast.LiteralExpr{Type: float64Desc, Value: lv}
		s, err := chtype.FormatSQLLiteral(float64Desc, lv)
		if err != nil {
			return makeErrAgg[R](err, ret)
		}
		pStrs[i] = s
	}
	return makeAgg[R](fnName, params, pStrs, args, argTypes, ret)
}

func Quantile[T Number](level float64, ex TypedExpr[T]) Agg[float64] {
	return singleQuantileAgg[float64]("quantile", level, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func Quantiles[T Number](levels []float64, ex TypedExpr[T]) Agg[[]float64] {
	return multiQuantileAgg[[]float64]("quantiles", levels, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, arrF64Desc)
}

func QuantileExact[T Number](level float64, ex TypedExpr[T]) Agg[T] {
	return singleQuantileAgg[T]("quantileExact", level, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, ex.TypeDesc())
}

func QuantilesExact[T Number](levels []float64, ex TypedExpr[T]) Agg[[]T] {
	return multiQuantileAgg[[]T]("quantilesExact", levels, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, arrayOfDesc(ex.TypeDesc()))
}

func QuantileExactInclusive[T Number](level float64, ex TypedExpr[T]) Agg[float64] {
	return singleQuantileAgg[float64]("quantileExactInclusive", level, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func QuantileExactExclusive[T Number](level float64, ex TypedExpr[T]) Agg[float64] {
	return singleQuantileAgg[float64]("quantileExactExclusive", level, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float64Desc)
}

func QuantileExactWeighted[T Number, W Integer](level float64, ex TypedExpr[T], weight TypedExpr[W]) Agg[float64] {
	return singleQuantileAgg[float64]("quantileExactWeighted", level,
		[]ast.Expr{ex.ExprAST(), weight.ExprAST()},
		[]chtype.TypeDesc{ex.TypeDesc(), weight.TypeDesc()},
		float64Desc,
	)
}

// QuantileTDigest emits ClickHouse `quantileTDigest(level)(ex)` returning Float32 (ClickHouse wire type).
func QuantileTDigest[T Number](level float64, ex TypedExpr[T]) Agg[float32] {
	return singleQuantileAgg[float32]("quantileTDigest", level, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, float32Desc)
}

// QuantilesTDigest emits ClickHouse `quantilesTDigest(levels...)(ex)` returning Array(Float32) (ClickHouse wire type).
func QuantilesTDigest[T Number](levels []float64, ex TypedExpr[T]) Agg[[]float32] {
	return multiQuantileAgg[[]float32]("quantilesTDigest", levels, []ast.Expr{ex.ExprAST()}, []chtype.TypeDesc{ex.TypeDesc()}, arrF32Desc)
}

// Retention emits ClickHouse `retention(cond1, cond2, ...)` returning Array(UInt8) for 1..32 conditions.
func Retention(conds ...Bool) Agg[[]uint8] {
	if len(conds) == 0 || len(conds) > 32 {
		return makeErrAgg[[]uint8](fmt.Errorf("expr.Retention: requires 1..32 conditions, got %d", len(conds)), arrU8Desc)
	}
	args := make([]ast.Expr, len(conds))
	argTypes := make([]chtype.TypeDesc, len(conds))
	for i, c := range conds {
		if c.IsOmitted() || c.ExprAST() == nil {
			return makeErrAgg[[]uint8](fmt.Errorf("expr.Retention: condition %d is nil or omitted", i), arrU8Desc)
		}
		args[i] = c.ExprAST()
		argTypes[i] = uint8Desc
	}
	return makeAgg[[]uint8]("retention", nil, nil, args, argTypes, arrU8Desc)
}

// TopK emits ClickHouse `topK(k)(ex)` returning Array(T).
func TopK[T any](k uint64, ex TypedExpr[T]) Agg[[]T] {
	ret := arrayOfDesc(ex.TypeDesc())
	if k == 0 {
		return makeErrAgg[[]T](fmt.Errorf("expr.TopK: k must be > 0"), ret)
	}
	return makeAgg[[]T]("topK",
		[]ast.Expr{ast.LiteralExpr{Type: uint64Desc, Value: k}},
		[]string{fmt.Sprint(k)},
		[]ast.Expr{ex.ExprAST()},
		[]chtype.TypeDesc{ex.TypeDesc()},
		ret,
	)
}

// TopKWeighted emits ClickHouse `topKWeighted(k)(ex, weight)` returning Array(T).
func TopKWeighted[T any, W Integer](k uint64, ex TypedExpr[T], weight TypedExpr[W]) Agg[[]T] {
	ret := arrayOfDesc(ex.TypeDesc())
	if k == 0 {
		return makeErrAgg[[]T](fmt.Errorf("expr.TopKWeighted: k must be > 0"), ret)
	}
	return makeAgg[[]T]("topKWeighted",
		[]ast.Expr{ast.LiteralExpr{Type: uint64Desc, Value: k}},
		[]string{fmt.Sprint(k)},
		[]ast.Expr{ex.ExprAST(), weight.ExprAST()},
		[]chtype.TypeDesc{ex.TypeDesc(), weight.TypeDesc()},
		ret,
	)
}

// FunnelMode represents a ClickHouse `windowFunnel` mode string flag.
type FunnelMode string

const (
	FunnelStrict              FunnelMode = "strict"
	FunnelStrictOrder         FunnelMode = "strict_order"
	FunnelStrictIncrease      FunnelMode = "strict_increase"
	FunnelStrictDeduplication FunnelMode = "strict_deduplication"
	FunnelStrictOnce          FunnelMode = "strict_once"
	FunnelAllowReentry        FunnelMode = "allow_reentry"
)

// FunnelAgg wraps Agg[uint8] with ClickHouse windowFunnel mode configuration
// (matching ClickHouse's UInt8 wire return type).
type FunnelAgg struct {
	Agg[uint8]
	windowSec uint64
}

// WindowFunnel builds `windowFunnel(windowSec[, modes...])(ts, conds...)`.
func WindowFunnel[T Temporal](windowSec uint64, ts TypedExpr[T], conds ...Bool) FunnelAgg {
	if ts == nil || ts.ExprAST() == nil {
		return FunnelAgg{Agg: makeErrAgg[uint8](fmt.Errorf("expr.WindowFunnel: timestamp expression is nil or omitted"), uint8Desc), windowSec: windowSec}
	}
	if len(conds) == 0 {
		return FunnelAgg{Agg: makeErrAgg[uint8](fmt.Errorf("expr.WindowFunnel: at least one condition is required"), uint8Desc), windowSec: windowSec}
	}
	args := make([]ast.Expr, 0, 1+len(conds))
	argTypes := make([]chtype.TypeDesc, 0, 1+len(conds))
	args = append(args, ts.ExprAST())
	argTypes = append(argTypes, ts.TypeDesc())
	for i, c := range conds {
		if c.IsOmitted() || c.ExprAST() == nil {
			return FunnelAgg{
				Agg:       makeErrAgg[uint8](fmt.Errorf("expr.WindowFunnel: condition %d is nil or omitted", i), uint8Desc),
				windowSec: windowSec,
			}
		}
		args = append(args, c.ExprAST())
		argTypes = append(argTypes, uint8Desc)
	}
	pLit := ast.LiteralExpr{Type: uint64Desc, Value: windowSec}
	agg := makeAgg[uint8]("windowFunnel",
		[]ast.Expr{pLit},
		[]string{fmt.Sprint(windowSec)},
		args,
		argTypes,
		uint8Desc,
	)
	return FunnelAgg{Agg: agg, windowSec: windowSec}
}

// Modes sets ClickHouse windowFunnel modes (e.g., FunnelStrictOrder, FunnelStrictDeduplication).
func (f FunnelAgg) Modes(modes ...FunnelMode) FunnelAgg {
	if f.err != nil {
		return f
	}
	params := make([]ast.Expr, 0, 1+len(modes))
	pStrs := make([]string, 0, 1+len(modes))
	params = append(params, ast.LiteralExpr{Type: uint64Desc, Value: f.windowSec})
	pStrs = append(pStrs, fmt.Sprint(f.windowSec))
	for _, m := range modes {
		params = append(params, ast.LiteralExpr{Type: stringDesc, Value: string(m)})
		pStrs = append(pStrs, ast.QuoteString(string(m)))
	}
	f.params = params
	f.paramStrs = pStrs
	f.Agg = f.rebuild()
	return f
}

// Aggregate state merge functions with fail-fast ClickHouse Code 43 validation.

func splitAggSig(sig string) (name string, rawParams string) {
	open := strings.IndexByte(sig, '(')
	if open < 0 || !strings.HasSuffix(sig, ")") {
		return sig, ""
	}
	return sig[:open], sig[open+1 : len(sig)-1]
}

func mergeState[T any](st TypedExpr[cktype.AggState[T]], expectedFunc string) Expr[T] {
	sd := st.TypeDesc()
	aggName, rawParams := splitAggSig(sd.AggFunc())
	retDesc := inferMergedType[T](sd, aggName)
	if sd.Kind() != chtype.AggregateFunction || aggName == "" {
		return FromAST[T](ast.ErrExpr{
			Err:  fmt.Errorf("expr.Merge: argument has type %s, expected AggregateFunction(...)", sd.Format()),
			Type: retDesc,
		}, retDesc)
	}
	if expectedFunc != "" && aggName != expectedFunc {
		return FromAST[T](ast.ErrExpr{
			Err: fmt.Errorf("expr.%sMerge: state has %s (AggFunc=%q), expected %q — ClickHouse Code 43 mismatch (use expr.Merge or matching *Merge, or produce state via .StateIf)",
				expectedFunc, sd.Format(), aggName, expectedFunc),
			Type: retDesc,
		}, retDesc)
	}
	var params []ast.Expr
	if rawParams != "" {
		params = append(params, ast.RawTokenExpr{Token: rawParams})
	}
	node := ast.FuncExpr{
		Name:   aggName + "Merge",
		Params: params,
		Args:   []ast.Expr{st.ExprAST()},
		Type:   retDesc,
	}
	return FromAST[T](node, retDesc)
}

func inferMergedType[T any](sd chtype.TypeDesc, aggName string) chtype.TypeDesc {
	args := sd.AggArgs()
	if len(args) > 0 {
		switch aggName {
		case "sum", "sumIf", "sumDistinct":
			return widenSumDecimalDesc(args[0])
		case "min", "max", "argMax", "argMin", "quantileExact", "quantileExactIf":
			return args[0]
		case "sumArray", "sumArrayIf":
			if el := chtype.UnwrapValueType(args[0]).Elem(); el.Valid() {
				return widenSumDecimalDesc(el)
			}
		case "quantileTDigest", "quantileTDigestIf":
			return float32Desc
		case "quantilesTDigest", "quantilesTDigestIf":
			return arrF32Desc
		case "avg", "avgIf",
			"quantile", "quantileIf",
			"quantileExactInclusive", "quantileExactInclusiveIf",
			"quantileExactExclusive", "quantileExactExclusiveIf",
			"quantileExactWeighted", "quantileExactWeightedIf",
			"stddevPop", "stddevPopIf", "stddevSamp", "stddevSampIf",
			"varPop", "varPopIf", "varSamp", "varSampIf":
			if aggName == "avg" || aggName == "avgIf" {
				if chtype.UnwrapValueType(args[0]).Kind() == chtype.Decimal {
					return args[0]
				}
			}
			return float64Desc
		case "quantiles", "quantilesIf":
			return arrF64Desc
		case "quantilesExact", "quantilesExactIf", "topK", "topKIf", "topKWeighted", "topKWeightedIf":
			if arr := arrayOfDesc(args[0]); arr.Valid() {
				return arr
			}
		case "windowFunnel", "windowFunnelIf":
			return uint8Desc
		case "retention", "retentionIf":
			return arrU8Desc
		case "count", "countIf", "uniqExact", "uniqCombined":
			return uint64Desc
		}
	}
	switch aggName {
	case "count", "countIf":
		return uint64Desc
	case "retention", "retentionIf":
		return arrU8Desc
	case "windowFunnel", "windowFunnelIf":
		return uint8Desc
	}
	if k := chtype.GoScalarKind[T](); k != chtype.Invalid {
		if d, err := chtype.Parse(k.String()); err == nil {
			return d
		}
	}
	return stringDesc
}

// Merge automatically derives `<AggFunc>Merge` (including parametric prefixes like
// `quantileTDigestMerge(0.99)`) directly from st's AggregateFunction descriptor.
func Merge[T any](st TypedExpr[cktype.AggState[T]]) Expr[T] {
	return mergeState(st, "")
}

// SumMerge merges an AggregateFunction(sum, T) state and fails ToSQL() on Code 43 mismatch
// (e.g., if given sumIfState instead of sumState / sumStateIf).
func SumMerge[T Summable](st TypedExpr[cktype.AggState[T]]) Expr[T] {
	return mergeState(st, "sum")
}

// SumIfMerge merges an AggregateFunction(sumIf, T, UInt8) state and fails ToSQL() on mismatch.
func SumIfMerge[T Summable](st TypedExpr[cktype.AggState[T]]) Expr[T] {
	return mergeState(st, "sumIf")
}

// ArgMaxMerge merges an AggregateFunction(argMax, T, V) state and fails ToSQL() on mismatch.
func ArgMaxMerge[T any](st TypedExpr[cktype.AggState[T]]) Expr[T] {
	return mergeState(st, "argMax")
}

// QuantileTDigestMerge merges an AggregateFunction(quantileTDigest(level), T) state.
func QuantileTDigestMerge(st TypedExpr[cktype.AggState[float32]]) Expr[float32] {
	return mergeState(st, "quantileTDigest")
}

// Window types & specifications.

// WindowBound defines a window frame start or end bound (supports both numeric and INTERVAL offsets).
type WindowBound struct {
	node ast.WindowBoundNode
}

func UnboundedPreceding() WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "UNBOUNDED PRECEDING"}}
}

func CurrentRow() WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "CURRENT ROW"}}
}

func UnboundedFollowing() WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "UNBOUNDED FOLLOWING"}}
}

func Preceding(n uint64) WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "PRECEDING", Offset: ast.LiteralExpr{Type: uint64Desc, Value: n}}}
}

func Following(n uint64) WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "FOLLOWING", Offset: ast.LiteralExpr{Type: uint64Desc, Value: n}}}
}

// PrecedingInterval defines a time-based `INTERVAL n UNIT PRECEDING` window frame bound.
func PrecedingInterval(n int64, unit cktype.IntervalUnit) WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "PRECEDING", Offset: ast.IntervalExpr{Value: n, Unit: unit}}}
}

// FollowingInterval defines a time-based `INTERVAL n UNIT FOLLOWING` window frame bound.
func FollowingInterval(n int64, unit cktype.IntervalUnit) WindowBound {
	return WindowBound{node: ast.WindowBoundNode{Kind: "FOLLOWING", Offset: ast.IntervalExpr{Value: n, Unit: unit}}}
}

// WindowSpec defines an immutable ClickHouse window specification (`PARTITION BY ... ORDER BY ... RANGE/ROWS ...`).
type WindowSpec struct {
	node ast.WindowSpecNode
}

// WindowDef starts an empty WindowSpec.
func WindowDef() WindowSpec { return WindowSpec{} }

// SpecAST exposes the internal AST WindowSpecNode.
func (w WindowSpec) SpecAST() ast.WindowSpecNode { return w.node }

func (w WindowSpec) Ref(name string) WindowSpec { w.node.RefName = name; return w }

func (w WindowSpec) PartitionBy(cols ...AnyExpr) WindowSpec {
	out := append([]ast.Expr(nil), w.node.PartitionBy...)
	for _, c := range cols {
		out = append(out, c.ExprAST())
	}
	w.node.PartitionBy = out
	return w
}

func (w WindowSpec) OrderBy(orders ...Order) WindowSpec {
	out := append([]ast.OrderNode(nil), w.node.OrderBy...)
	for _, o := range orders {
		out = append(out, o.OrderAST())
	}
	w.node.OrderBy = out
	return w
}

func (w WindowSpec) RowsBetween(start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits = "ROWS"
	w.node.FrameStart = &s
	w.node.FrameEnd = &e
	return w
}

func (w WindowSpec) RangeBetween(start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits = "RANGE"
	w.node.FrameStart = &s
	w.node.FrameEnd = &e
	return w
}

func (w WindowSpec) GroupsBetween(start, end WindowBound) WindowSpec {
	s, e := start.node, end.node
	w.node.FrameUnits = "GROUPS"
	w.node.FrameStart = &s
	w.node.FrameEnd = &e
	return w
}

// Window represents a typed SQL window function call embedding Expr[T].
type Window[T any] struct {
	Expr[T]
	base         ast.Expr
	nullBehavior string
	windowName   string
	windowSpec   *ast.WindowSpecNode
	retType      chtype.TypeDesc
}

// WindowFromAST constructs a Window[T] from a raw AST function or fragment expression.
func WindowFromAST[T any](node ast.Expr, typ chtype.TypeDesc) Window[T] {
	w := Window[T]{
		Expr:    FromAST[T](node, typ),
		base:    node,
		retType: typ,
	}
	switch n := node.(type) {
	case ast.FuncExpr:
		w.nullBehavior = n.NullBehavior
		w.windowName = n.WindowName
		w.windowSpec = n.WindowSpec
		n.NullBehavior = ""
		n.WindowName = ""
		n.WindowSpec = nil
		w.base = n
	case ast.OverExpr:
		w.nullBehavior = n.NullBehavior
		w.windowName = n.WindowName
		w.windowSpec = n.WindowSpec
		w.base = n.Inner
	}
	return w
}

func (w Window[T]) rebuild() Window[T] {
	if _, isErr := w.node.(ast.ErrExpr); isErr {
		return w
	}
	if _, isErr := w.base.(ast.ErrExpr); isErr {
		return w
	}
	if fn, ok := w.base.(ast.FuncExpr); ok {
		fn.NullBehavior = w.nullBehavior
		fn.WindowName = w.windowName
		fn.WindowSpec = w.windowSpec
		w.Expr = FromAST[T](fn, w.retType)
		return w
	}
	ov := ast.OverExpr{
		Inner:        w.base,
		NullBehavior: w.nullBehavior,
		WindowName:   w.windowName,
		WindowSpec:   w.windowSpec,
		Type:         w.retType,
	}
	w.Expr = FromAST[T](ov, w.retType)
	return w
}

func (w Window[T]) Over(spec WindowSpec) Window[T] {
	sn := spec.SpecAST()
	w.windowSpec = &sn
	w.windowName = ""
	return w.rebuild()
}

func (w Window[T]) OverNamed(name string) Window[T] {
	w.windowName = name
	w.windowSpec = nil
	return w.rebuild()
}

func (w Window[T]) IgnoreNulls() Window[T] {
	w.nullBehavior = "IGNORE NULLS"
	return w.rebuild()
}

func (w Window[T]) RespectNulls() Window[T] {
	w.nullBehavior = "RESPECT NULLS"
	return w.rebuild()
}

// WindowCall invokes any ClickHouse window function with a typed return descriptor.
func WindowCall[T any](name string, retType cktype.Type[T], args ...AnyExpr) Window[T] {
	d, err := parseTypeDesc(retType)
	if err != nil {
		return WindowFromAST[T](ast.ErrExpr{Err: err}, d)
	}
	if err := sqllex.ValidateIdentifierRole(name, "window function"); err != nil {
		return WindowFromAST[T](ast.ErrExpr{Err: err, Type: d}, d)
	}
	nodes := make([]ast.Expr, len(args))
	for i, a := range args {
		if a == nil || a.ExprAST() == nil {
			return WindowFromAST[T](ast.ErrExpr{
				Err:  fmt.Errorf("expr.WindowCall(%q): argument %d is nil or omitted", name, i),
				Type: d,
			}, d)
		}
		nodes[i] = a.ExprAST()
	}
	return WindowFromAST[T](ast.FuncExpr{Name: name, Args: nodes, Type: d}, d)
}

// Standard ClickHouse window functions.

func RowNumber() Window[uint64] {
	return WindowFromAST[uint64](ast.FuncExpr{Name: "row_number", Type: uint64Desc}, uint64Desc)
}

func Rank() Window[uint64] {
	return WindowFromAST[uint64](ast.FuncExpr{Name: "rank", Type: uint64Desc}, uint64Desc)
}

func DenseRank() Window[uint64] {
	return WindowFromAST[uint64](ast.FuncExpr{Name: "dense_rank", Type: uint64Desc}, uint64Desc)
}

func LagInFrame[T any](ex TypedExpr[T], offset ...int) Window[T] {
	if len(offset) > 1 {
		return WindowFromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.LagInFrame: accepts at most 1 offset, got %d", len(offset)), Type: ex.TypeDesc()}, ex.TypeDesc())
	}
	args := []ast.Expr{ex.ExprAST()}
	if len(offset) == 1 {
		args = append(args, ast.LiteralExpr{Type: int64Desc, Value: int64(offset[0])})
	}
	return WindowFromAST[T](ast.FuncExpr{Name: "lagInFrame", Args: args, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func LeadInFrame[T any](ex TypedExpr[T], offset ...int) Window[T] {
	if len(offset) > 1 {
		return WindowFromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.LeadInFrame: accepts at most 1 offset, got %d", len(offset)), Type: ex.TypeDesc()}, ex.TypeDesc())
	}
	args := []ast.Expr{ex.ExprAST()}
	if len(offset) == 1 {
		args = append(args, ast.LiteralExpr{Type: int64Desc, Value: int64(offset[0])})
	}
	return WindowFromAST[T](ast.FuncExpr{Name: "leadInFrame", Args: args, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func LagInFrameDefault[T any](ex TypedExpr[T], offset int, def TypedExpr[T]) Window[T] {
	args := []ast.Expr{
		ex.ExprAST(),
		ast.LiteralExpr{Type: int64Desc, Value: int64(offset)},
		def.ExprAST(),
	}
	return WindowFromAST[T](ast.FuncExpr{Name: "lagInFrame", Args: args, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func LeadInFrameDefault[T any](ex TypedExpr[T], offset int, def TypedExpr[T]) Window[T] {
	args := []ast.Expr{
		ex.ExprAST(),
		ast.LiteralExpr{Type: int64Desc, Value: int64(offset)},
		def.ExprAST(),
	}
	return WindowFromAST[T](ast.FuncExpr{Name: "leadInFrame", Args: args, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func FirstValue[T any](ex TypedExpr[T]) Window[T] {
	return WindowFromAST[T](ast.FuncExpr{Name: "first_value", Args: []ast.Expr{ex.ExprAST()}, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func LastValue[T any](ex TypedExpr[T]) Window[T] {
	return WindowFromAST[T](ast.FuncExpr{Name: "last_value", Args: []ast.Expr{ex.ExprAST()}, Type: ex.TypeDesc()}, ex.TypeDesc())
}

func NthValue[T any](ex TypedExpr[T], n uint64) Window[T] {
	if n == 0 {
		return WindowFromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.NthValue: n must be >= 1"), Type: ex.TypeDesc()}, ex.TypeDesc())
	}
	return WindowFromAST[T](ast.FuncExpr{
		Name: "nth_value",
		Args: []ast.Expr{ex.ExprAST(), ast.LiteralExpr{Type: uint64Desc, Value: n}},
		Type: ex.TypeDesc(),
	}, ex.TypeDesc())
}

func Ntile(n uint64) Window[uint64] {
	if n == 0 {
		return WindowFromAST[uint64](ast.ErrExpr{Err: fmt.Errorf("expr.Ntile: n must be >= 1"), Type: uint64Desc}, uint64Desc)
	}
	return WindowFromAST[uint64](ast.FuncExpr{
		Name: "ntile",
		Args: []ast.Expr{ast.LiteralExpr{Type: uint64Desc, Value: n}},
		Type: uint64Desc,
	}, uint64Desc)
}
