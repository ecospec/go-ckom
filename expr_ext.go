package ckom

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type caseBranchData struct {
	when AnyExpr
	then AnyExpr
}

type caseState[R any] struct {
	target  AnyExpr
	hasTgt  bool
	branches []caseBranchData
	elseVal AnyExpr
	hasElse bool
	err     error
}

// CaseBuilder constructs a searched CASE WHEN ... THEN ... [ELSE ...] END expression.
type CaseBuilder[R any] struct{ state caseState[R] }

// CaseBranch awaits Then to complete a WHEN branch.
type CaseBranch[R any] struct {
	builder CaseBuilder[R]
	cond    BoolExpr
}

// CaseValueBuilder constructs a simple CASE target WHEN ... THEN ... [ELSE ...] END expression.
type CaseValueBuilder[R any] struct{ state caseState[R] }

// CaseValueBranch awaits Then to complete a WHEN branch.
type CaseValueBranch[R any] struct {
	builder CaseValueBuilder[R]
	value   AnyExpr
}

func Case[R any]() CaseBuilder[R] { return CaseBuilder[R]{} }

func CaseValue[R any](target AnyExpr) CaseValueBuilder[R] {
	return CaseValueBuilder[R]{state: caseState[R]{target: target, hasTgt: true}}
}

func (b CaseBuilder[R]) When(cond BoolExpr) CaseBranch[R] {
	return CaseBranch[R]{builder: b, cond: cond}
}

func (br CaseBranch[R]) Then(result Expr[R]) CaseBuilder[R] { return br.ThenAny(result) }

func (br CaseBranch[R]) ThenAny(result AnyExpr) CaseBuilder[R] {
	b := br.builder
	b.state.branches = append(slices.Clone(b.state.branches), caseBranchData{when: br.cond, then: result})
	return b
}

func (b CaseBuilder[R]) Else(result Expr[R]) CaseBuilder[R] { return b.ElseAny(result) }

func (b CaseBuilder[R]) ElseAny(result AnyExpr) CaseBuilder[R] {
	if b.state.hasElse {
		b.state.err = cmp.Or(b.state.err, fmt.Errorf("CASE supports at most one ELSE branch"))
		return b
	}
	b.state.elseVal, b.state.hasElse = result, true
	return b
}

func (b CaseBuilder[R]) End() Expr[R] { return buildCaseExpr(b.state) }

func (b CaseValueBuilder[R]) When(value AnyExpr) CaseValueBranch[R] {
	return CaseValueBranch[R]{builder: b, value: value}
}

func (br CaseValueBranch[R]) Then(result Expr[R]) CaseValueBuilder[R] { return br.ThenAny(result) }

func (br CaseValueBranch[R]) ThenAny(result AnyExpr) CaseValueBuilder[R] {
	b := br.builder
	b.state.branches = append(slices.Clone(b.state.branches), caseBranchData{when: br.value, then: result})
	return b
}

func (b CaseValueBuilder[R]) Else(result Expr[R]) CaseValueBuilder[R] { return b.ElseAny(result) }

func (b CaseValueBuilder[R]) ElseAny(result AnyExpr) CaseValueBuilder[R] {
	if b.state.hasElse {
		b.state.err = cmp.Or(b.state.err, fmt.Errorf("CASE supports at most one ELSE branch"))
		return b
	}
	b.state.elseVal, b.state.hasElse = result, true
	return b
}

func (b CaseValueBuilder[R]) End() Expr[R] { return buildCaseExpr(b.state) }

func buildCaseExpr[R any](s caseState[R]) Expr[R] {
	if s.err != nil {
		return invalidExpr[R](s.err)
	}
	if len(s.branches) == 0 {
		return invalidExpr[R](fmt.Errorf("CASE requires at least one WHEN branch"))
	}
	var children []AnyExpr
	var nodeCase ir.CaseExpr
	if s.hasTgt {
		children = append(children, s.target)
		nodeCase.Target = node(s.target)
	}
	nodeCase.Whens = make([]ir.CaseWhen, len(s.branches))
	var resType TypeInfo
	typeConsistent := true
	hasNullBranch := false
	checkResultType := func(e AnyExpr) {
		d := dataOf(e)
		if d.null {
			hasNullBranch = true
			return
		}
		if d.typ.Kind() == chtype.Invalid {
			typeConsistent = false
			return
		}
		if !resType.Valid() {
			resType = TypeInfo{d.typ}
			return
		}
		if !resType.Equal(TypeInfo{d.typ}) {
			typeConsistent = false
		}
	}
	for i, br := range s.branches {
		children = append(children, br.when, br.then)
		nodeCase.Whens[i] = ir.CaseWhen{When: node(br.when), Then: node(br.then)}
		checkResultType(br.then)
	}
	if s.hasElse {
		children = append(children, s.elseVal)
		nodeCase.Else = node(s.elseVal)
		checkResultType(s.elseVal)
	}
	var typ TypeInfo
	if typeConsistent && !hasNullBranch {
		typ = resType
	}
	return makeExpr[R](nodeCase, typ, children...)
}

// IntervalExpr constructs an INTERVAL (expr) UNIT expression.
func IntervalExpr(value AnyExpr, unit cktype.IntervalUnit) Expr[cktype.Interval] {
	k, ok := chtype.IntervalKind(unit)
	if !ok {
		return invalidExpr[cktype.Interval](fmt.Errorf("invalid interval unit %d", unit))
	}
	return makeExpr[cktype.Interval](ir.IntervalExpr{Value: node(value), Unit: unit}, TypeInfo{scalarTypes[k]}, value)
}

// IntervalLit constructs an INTERVAL literal with the given count and unit.
func IntervalLit(value int64, unit cktype.IntervalUnit) Expr[cktype.Interval] {
	iv, err := cktype.NewInterval(value, unit)
	if err != nil {
		return invalidExpr[cktype.Interval](err)
	}
	k, _ := chtype.IntervalKind(unit)
	return Literal(DataType[cktype.Interval]{desc: scalarTypes[k]}, iv)
}

// Extract constructs EXTRACT(part FROM expr).
func Extract[R any](part string, expr AnyExpr) Expr[R] {
	e := makeExpr[R](ir.ExtractExpr{Part: part, Expr: node(expr)}, TypeInfo{}, expr)
	e.err = cmp.Or(e.err, sqllex.ValidateIdentifierRole(part, "extract part"))
	return e
}

func NotBetween[T any](x Expr[T], low, high T) BoolExpr {
	t := TypeInfo{dataOf(x).typ}.UnwrapStorage()
	return NotBetweenExpr(x, valueExpr[T](t, low, false), valueExpr[T](t, high, false))
}

func NotBetweenExpr[T any](x, low, high Expr[T]) BoolExpr {
	e := makeExpr[bool](ir.NotBetween{Expr: node(x), Low: node(low), High: node(high)}, Bool().TypeInfo(), x, low, high)
	if dataOf(low).null || dataOf(high).null {
		e.err = cmp.Or(e.err, fmt.Errorf("BETWEEN requires non-NULL bounds"))
	}
	return e
}

func GlobalIn[T any](x Expr[T], values []T) BoolExpr    { return globalInValues(x, values, false) }
func GlobalNotIn[T any](x Expr[T], values []T) BoolExpr { return globalInValues(x, values, true) }
func GlobalInOpt[T any](x Expr[T], values []T) BoolExpr {
	if len(values) == 0 {
		return omitted()
	}
	return GlobalIn(x, values)
}
func GlobalNotInOpt[T any](x Expr[T], values []T) BoolExpr {
	if len(values) == 0 {
		return omitted()
	}
	return GlobalNotIn(x, values)
}

func globalInValues[T any](x Expr[T], values []T, negated bool) BoolExpr {
	elem := dataOf(x).typ
	items := make([]any, len(values))
	for i, value := range values {
		items[i] = normalizeIRValue(elem, value)
	}
	return inList(x, ir.InValues{Left: node(x), ElemType: elem, Values: items, Global: true}, negated, nil)
}

func GlobalInExprs[T any](x Expr[T], values ...Expr[T]) BoolExpr {
	return globalInExprs(x, values, false)
}
func GlobalNotInExprs[T any](x Expr[T], values ...Expr[T]) BoolExpr {
	return globalInExprs(x, values, true)
}

func globalInExprs[T any](x Expr[T], values []Expr[T], negated bool) BoolExpr {
	children := make([]AnyExpr, len(values))
	for i, v := range values {
		children[i] = v
	}
	return inList(x, ir.InValues{Left: node(x), Exprs: nodes(values), Global: true}, negated, children)
}

func GlobalInSubquery[T any](x Expr[T], q AnyQuery) BoolExpr {
	return globalInSubquery(x, q, false)
}
func GlobalNotInSubquery[T any](x Expr[T], q AnyQuery) BoolExpr {
	return globalInSubquery(x, q, true)
}

func globalInSubquery(x AnyExpr, q AnyQuery, negated bool) BoolExpr {
	p, err := planOf(q)
	list := ir.InSubquery{Left: node(x), Query: p, Global: true}
	var n ir.ExprNode = list
	if negated {
		n = ir.NotInSubquery(list)
	}
	e := makeExpr[bool](n, Bool().TypeInfo(), x)
	e.err = cmp.Or(e.err, err)
	if p != nil {
		if columns := planProjections(p); len(columns) > 1 {
			e.err = cmp.Or(e.err, fmt.Errorf("IN subquery requires exactly one projection"))
		}
	}
	return e
}

func IsDistinctFrom[T any](left Expr[T], right T) BoolExpr {
	return compareValue(ir.BinaryIsDistinctFrom, left, right)
}
func IsDistinctFromExpr[T any](left, right Expr[T]) BoolExpr {
	return compare(ir.BinaryIsDistinctFrom, left, right)
}
func IsNotDistinctFrom[T any](left Expr[T], right T) BoolExpr {
	return compareValue(ir.BinaryIsNotDistinctFrom, left, right)
}
func IsNotDistinctFromExpr[T any](left, right Expr[T]) BoolExpr {
	return compare(ir.BinaryIsNotDistinctFrom, left, right)
}

func IsTrue(x AnyExpr) BoolExpr    { return makeExpr[bool](ir.IsTrue{Expr: node(x)}, Bool().TypeInfo(), x) }
func IsFalse(x AnyExpr) BoolExpr   { return makeExpr[bool](ir.IsFalse{Expr: node(x)}, Bool().TypeInfo(), x) }
func IsUnknown(x AnyExpr) BoolExpr { return makeExpr[bool](ir.IsUnknown{Expr: node(x)}, Bool().TypeInfo(), x) }
func IsNotTrue(x AnyExpr) BoolExpr {
	return makeExpr[bool](ir.IsNotTrue{Expr: node(x)}, Bool().TypeInfo(), x)
}
func IsNotFalse(x AnyExpr) BoolExpr {
	return makeExpr[bool](ir.IsNotFalse{Expr: node(x)}, Bool().TypeInfo(), x)
}
func IsNotUnknown(x AnyExpr) BoolExpr {
	return makeExpr[bool](ir.IsNotUnknown{Expr: node(x)}, Bool().TypeInfo(), x)
}

func stringMatchOp[S ~string](op ir.BinaryOp, x Expr[S], pattern string) BoolExpr {
	return compareData(op, dataOf(x), valueExpr[string](String().TypeInfo(), pattern, false).expressionData)
}

func Regexp[S ~string](x Expr[S], pattern string) BoolExpr {
	return stringMatchOp(ir.BinaryRegexp, x, pattern)
}
func RegexpExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return compare(ir.BinaryRegexp, x, pattern)
}
func RegexpOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, Regexp)
}

func NotRegexp[S ~string](x Expr[S], pattern string) BoolExpr {
	return stringMatchOp(ir.BinaryNotRegexp, x, pattern)
}
func NotRegexpExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return compare(ir.BinaryNotRegexp, x, pattern)
}
func NotRegexpOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, NotRegexp)
}

func SimilarTo[S ~string](x Expr[S], pattern string) BoolExpr {
	return stringMatchOp(ir.BinarySimilarTo, x, pattern)
}
func SimilarToExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return compare(ir.BinarySimilarTo, x, pattern)
}
func SimilarToOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, SimilarTo)
}

func NotSimilarTo[S ~string](x Expr[S], pattern string) BoolExpr {
	return stringMatchOp(ir.BinaryNotSimilarTo, x, pattern)
}
func NotSimilarToExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return compare(ir.BinaryNotSimilarTo, x, pattern)
}
func NotSimilarToOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, NotSimilarTo)
}

// Div builds an integer division (left DIV right) expression.
func Div[R any](left, right AnyExpr) Expr[R] {
	return makeExpr[R](ir.Binary{Op: ir.BinaryIntDiv, Left: node(left), Right: node(right)}, TypeInfo{}, left, right)
}

// Mod builds a modulo (left MOD right) expression.
func Mod[R any](left, right AnyExpr) Expr[R] {
	return makeExpr[R](ir.Binary{Op: ir.BinaryModKW, Left: node(left), Right: node(right)}, TypeInfo{}, left, right)
}

func quantifiedSubquery(op ir.BinaryOp, qKind ir.QuantifierKind, left AnyExpr, q AnyQuery) BoolExpr {
	p, err := planOf(q)
	e := makeExpr[bool](ir.SubqueryQuantified{Left: node(left), Op: op, Quantifier: qKind, Query: p}, Bool().TypeInfo(), left)
	e.err = cmp.Or(e.err, err)
	if p != nil {
		if columns := planProjections(p); len(columns) > 1 {
			e.err = cmp.Or(e.err, fmt.Errorf("quantified subquery requires exactly one projection"))
		}
	}
	return e
}

func EqAny(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryEq, ir.QuantifierAny, left, q) }
func NeqAny(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryNe, ir.QuantifierAny, left, q) }
func LtAny(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryLt, ir.QuantifierAny, left, q) }
func LteAny(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryLe, ir.QuantifierAny, left, q) }
func GtAny(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryGt, ir.QuantifierAny, left, q) }
func GteAny(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryGe, ir.QuantifierAny, left, q) }

func EqAll(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryEq, ir.QuantifierAll, left, q) }
func NeqAll(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryNe, ir.QuantifierAll, left, q) }
func LtAll(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryLt, ir.QuantifierAll, left, q) }
func LteAll(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryLe, ir.QuantifierAll, left, q) }
func GtAll(left AnyExpr, q AnyQuery) BoolExpr  { return quantifiedSubquery(ir.BinaryGt, ir.QuantifierAll, left, q) }
func GteAll(left AnyExpr, q AnyQuery) BoolExpr { return quantifiedSubquery(ir.BinaryGe, ir.QuantifierAll, left, q) }

// IndexExpr builds an element access expression target[index].
func IndexExpr[R any](target, index AnyExpr) Expr[R] {
	var typ TypeInfo
	if targetType, ok := ExprTypeInfo(target); ok {
		switch u := targetType.UnwrapValue(); u.Kind() {
		case "Array":
			typ = u.Elem()
		case "Map":
			typ = u.Value()
		}
	}
	return makeExpr[R](ir.IndexExpr{Target: node(target), Index: node(index)}, typ, target, index)
}

// ArrayLiteral builds an inline ClickHouse array literal [elem1, elem2, ...].
func ArrayLiteral[T any](elems ...Expr[T]) Expr[[]T] {
	children := make([]AnyExpr, len(elems))
	var elemType TypeInfo
	consistent := len(elems) > 0
	for i, el := range elems {
		children[i] = el
		t, ok := ExprTypeInfo(el)
		if !ok {
			consistent = false
			continue
		}
		if !elemType.Valid() {
			elemType = t
		} else if !elemType.Equal(t) {
			consistent = false
		}
	}
	var arrType TypeInfo
	if consistent && elemType.Valid() {
		if parsed, err := ParseTypeInfo("Array(" + elemType.String() + ")"); err == nil {
			arrType = parsed
		}
	}
	return makeExpr[[]T](ir.ArrayLiteral{Elements: nodes(elems)}, arrType, children...)
}

// ArrayLiteralAny builds an inline ClickHouse array literal from heterogeneous expressions.
func ArrayLiteralAny(elems ...AnyExpr) Expr[[]any] {
	return makeExpr[[]any](ir.ArrayLiteral{Elements: nodes(elems)}, TypeInfo{}, elems...)
}

// Lambda builds a ClickHouse lambda expression (p1, p2, ...) -> body.
// It returns a Fragment so it is usable both as AnyExpr and in array functions accepting Fragment.
func Lambda(params []string, body AnyExpr) Fragment {
	if len(params) == 0 {
		return fragment(nil, expressionData{err: fmt.Errorf("lambda requires at least one parameter")})
	}
	bound := make(map[string]bool, len(params))
	var err error
	for _, p := range params {
		if e := ValidateIdentifier(p); e != nil {
			err = cmp.Or(err, e)
		}
		if bound[p] {
			err = cmp.Or(err, fmt.Errorf("duplicate lambda parameter %q", p))
		}
		bound[p] = true
	}
	d := makeExpr[any](ir.Lambda{Params: slices.Clone(params), Body: node(body)}, TypeInfo{}, body).expressionData
	d.err = cmp.Or(err, d.err)
	if len(d.refs) != 0 {
		filtered := make([]ir.ColumnRef, 0, len(d.refs))
		for _, ref := range d.refs {
			if ref.SourceID == 0 && bound[ref.Name] {
				continue
			}
			filtered = append(filtered, ref)
		}
		d.refs = filtered
	}
	return Fragment{expressionData: d, parts: []ir.FragmentPart{ir.RawExpr(d.node)}}
}

// Filter attaches FILTER (WHERE pred) to a window/aggregate expression inside any CAST or OVER.
func Filter[T any](w WindowExpr[T], pred BoolExpr) WindowExpr[T] {
	if isNil(w) {
		return windowExpr[T]{expression: invalidExpr[T](fmt.Errorf("missing window expression"))}
	}
	if isOmitted(pred) {
		return w
	}
	d := w.windowData()
	e := dataOf(w)
	p := dataOf(pred)
	if d.call == nil && e.err == nil {
		e.err = fmt.Errorf("missing window expression")
	}
	d.call = ir.AggregateFilter{Call: d.call, Where: p.node}
	e.err = cmp.Or(e.err, p.err)
	e.omits = e.omits || p.omits
	e.refs = concatRefs(e.refs, p.refs)
	e.node = wrapWindowCasts(d.call, d.casts)
	return windowExpr[T]{expression[T]{e}, d}
}

// AggFilter is an alias for Filter.
func AggFilter[T any](w WindowExpr[T], pred BoolExpr) WindowExpr[T] { return Filter(w, pred) }

// IgnoreNulls attaches IGNORE NULLS to a window expression inside any CAST or OVER.
func IgnoreNulls[T any](w WindowExpr[T]) WindowExpr[T] {
	return windowNullTreatment(w, ir.NullTreatmentIgnoreNulls)
}

// RespectNulls attaches RESPECT NULLS to a window expression inside any CAST or OVER.
func RespectNulls[T any](w WindowExpr[T]) WindowExpr[T] {
	return windowNullTreatment(w, ir.NullTreatmentRespectNulls)
}

func windowNullTreatment[T any](w WindowExpr[T], treatment ir.NullTreatment) WindowExpr[T] {
	if isNil(w) {
		return windowExpr[T]{expression: invalidExpr[T](fmt.Errorf("missing window expression"))}
	}
	d := w.windowData()
	e := dataOf(w)
	if d.call == nil && e.err == nil {
		e.err = fmt.Errorf("missing window expression")
	}
	d.call = ir.WindowNullTreatment{Call: d.call, Treatment: treatment}
	e.node = wrapWindowCasts(d.call, d.casts)
	return windowExpr[T]{expression[T]{e}, d}
}

type columnTransformers struct {
	except   []string
	replace  []ir.Alias
	apply    []string
	children []AnyExpr
	err      error
}

func (c columnTransformers) withExcept(cols []string) columnTransformers {
	if len(cols) == 0 {
		c.err = cmp.Or(c.err, fmt.Errorf("EXCEPT requires at least one column"))
		return c
	}
	out := slices.Clone(c.except)
	for _, col := range cols {
		c.err = cmp.Or(c.err, ValidateIdentifier(col))
		out = append(out, col)
	}
	c.except = out
	return c
}

func (c columnTransformers) withReplace(repls []AnyExpr) columnTransformers {
	if len(repls) == 0 {
		c.err = cmp.Or(c.err, fmt.Errorf("REPLACE requires at least one aliased expression"))
		return c
	}
	out := slices.Clone(c.replace)
	children := slices.Clone(c.children)
	for _, repl := range repls {
		d := dataOf(repl)
		c.err = cmp.Or(c.err, d.err)
		if a, ok := d.node.(ir.Alias); ok {
			c.err = cmp.Or(c.err, ValidateIdentifier(a.Alias))
			out = append(out, a)
			children = append(children, repl)
		} else {
			c.err = cmp.Or(c.err, fmt.Errorf("REPLACE requires aliased expressions"))
		}
	}
	c.replace, c.children = out, children
	return c
}

func (c columnTransformers) withApply(fns []string) columnTransformers {
	if len(fns) == 0 {
		c.err = cmp.Or(c.err, fmt.Errorf("APPLY requires at least one function"))
		return c
	}
	out := slices.Clone(c.apply)
	for _, fn := range fns {
		c.err = cmp.Or(c.err, sqllex.ValidateIdentifierRole(fn, "function"))
		out = append(out, fn)
	}
	c.apply = out
	return c
}

func (c columnTransformers) exprData(n ir.ExprNode) expressionData {
	d := makeExpr[any](n, TypeInfo{}, c.children...).expressionData
	d.err = cmp.Or(c.err, d.err)
	return d
}

// StarExpr represents * (or alias.*) with optional EXCEPT/REPLACE/APPLY transformers.
type StarExpr struct {
	sourceAlias string
	tx          columnTransformers
}

func Star() StarExpr                         { return StarExpr{} }
func AllExcept(cols ...string) StarExpr      { return (StarExpr{}).Except(cols...) }
func AllReplace(repls ...AnyExpr) StarExpr   { return (StarExpr{}).Replace(repls...) }
func AllApply(fns ...string) StarExpr        { return (StarExpr{}).Apply(fns...) }

func (s StarExpr) From(alias string) StarExpr {
	s.sourceAlias = alias
	s.tx.err = cmp.Or(s.tx.err, ValidateIdentifier(alias))
	return s
}
func (s StarExpr) Except(cols ...string) StarExpr {
	s.tx = s.tx.withExcept(cols)
	return s
}
func (s StarExpr) Replace(repls ...AnyExpr) StarExpr {
	s.tx = s.tx.withReplace(repls)
	return s
}
func (s StarExpr) Apply(fns ...string) StarExpr {
	s.tx = s.tx.withApply(fns)
	return s
}
func (s StarExpr) irExpr() ir.ExprNode { return s.exprData().node }
func (s StarExpr) exprType() chtype.TypeDesc { return chtype.TypeDesc{} }
func (s StarExpr) exprData() expressionData {
	return s.tx.exprData(ir.StarExpr{
		SourceAlias: s.sourceAlias,
		Except:      slices.Clone(s.tx.except),
		Replace:     slices.Clone(s.tx.replace),
		Apply:       slices.Clone(s.tx.apply),
	})
}

// ColumnsExpr represents COLUMNS('pattern') with optional EXCEPT/REPLACE/APPLY transformers.
type ColumnsExpr struct {
	pattern string
	tx      columnTransformers
}

func ColumnsMatch(pattern string) ColumnsExpr { return ColumnsExpr{pattern: pattern} }

func (c ColumnsExpr) Except(cols ...string) ColumnsExpr {
	c.tx = c.tx.withExcept(cols)
	return c
}
func (c ColumnsExpr) Replace(repls ...AnyExpr) ColumnsExpr {
	c.tx = c.tx.withReplace(repls)
	return c
}
func (c ColumnsExpr) Apply(fns ...string) ColumnsExpr {
	c.tx = c.tx.withApply(fns)
	return c
}
func (c ColumnsExpr) irExpr() ir.ExprNode { return c.exprData().node }
func (c ColumnsExpr) exprType() chtype.TypeDesc { return chtype.TypeDesc{} }
func (c ColumnsExpr) exprData() expressionData {
	return c.tx.exprData(ir.ColumnsExpr{
		Pattern: c.pattern,
		Except:  slices.Clone(c.tx.except),
		Replace: slices.Clone(c.tx.replace),
		Apply:   slices.Clone(c.tx.apply),
	})
}

// TryCast emits accurateCastOrNull(expr, 'TargetType') returning a NullableExpr[T].
func TryCast[T any](expr AnyExpr, target DataType[T]) NullableExpr[T] {
	e := dataOf(TryCastToTypeInfo[T](expr, target.TypeInfo()))
	e.err = cmp.Or(target.typeError(), e.err)
	return expression[cktype.Option[T]]{e}
}

// TryCastToTypeInfo emits accurateCastOrNull(expr, 'TargetType') using parsed TypeInfo.
func TryCastToTypeInfo[T any](expr AnyExpr, target TypeInfo) NullableExpr[T] {
	nt, err := nullableType(target.desc)
	e := makeExpr[cktype.Option[T]](ir.TryCast{Expr: node(expr), TargetType: target.desc}, TypeInfo{nt}, expr)
	e.err = cmp.Or(e.err, err)
	return e
}

func CurrentDate() Expr[cktype.Date] {
	return expression[cktype.Date]{expressionData{node: ir.KeywordExpr("CURRENT_DATE"), typ: Date().desc}}
}
func CurrentTimestamp() Expr[time.Time] {
	return expression[time.Time]{expressionData{node: ir.KeywordExpr("CURRENT_TIMESTAMP"), typ: DateTime().desc}}
}
func CurrentUser() Expr[string] {
	return expression[string]{expressionData{node: ir.KeywordExpr("CURRENT_USER"), typ: String().desc}}
}
