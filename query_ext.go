package ckom

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

// NewScalarCTE constructs a scalar WITH expr AS name CTE.
func NewScalarCTE(name string, expr AnyExpr) CTE {
	d := dataOf(expr)
	err := cmp.Or(d.err, ValidateIdentifier(name))
	id := nextSourceID()
	return CTE{
		def:  &ir.CTE{SourceID: id, Name: name, Scalar: true, Expr: d.node},
		id:   id,
		refs: d.refs,
		err:  err,
	}
}

// NewRecursiveCTE constructs a WITH RECURSIVE name AS (...) CTE.
func NewRecursiveCTE(name string, q AnyQuery) CTE {
	c := NewCTE(name, q)
	if c.def != nil {
		def := *c.def
		def.Recursive = true
		c.def = &def
	}
	return c
}

// WithExpr adds a scalar WITH expr AS name clause to the query.
func (q Query[E]) WithExpr(name string, expr AnyExpr) Query[E] {
	return q.With(NewScalarCTE(name, expr))
}

// WithRecursive adds recursive CTEs to the query.
func (q Query[E]) WithRecursive(ctes ...CTE) Query[E] {
	out := slices.Grow(q.plan.With[:len(q.plan.With):len(q.plan.With)], len(ctes))
	for _, c := range ctes {
		if c.def == nil {
			q.err = cmp.Or(q.err, fmt.Errorf("missing CTE definition"))
			continue
		}
		def := *c.def
		def.Recursive = true
		q.err = cmp.Or(q.err, c.err)
		q.refs = concatRefs(q.refs, c.refs)
		out = append(out, def)
	}
	q.plan.With = out
	return q
}

// DistinctOn sets SELECT DISTINCT ON (exprs...).
func (q Query[E]) DistinctOn(exprs ...AnyExpr) Query[E] {
	if len(exprs) == 0 {
		q.err = cmp.Or(q.err, fmt.Errorf("DISTINCT ON requires at least one expression"))
		return q
	}
	q, nodes := q.addExprs(exprs...)
	q.plan.DistinctOn = slices.Concat(q.plan.DistinctOn, nodes)
	return q
}

func Semi() JoinOption    { return JoinOption{strictness: ir.StrictnessSemi} }
func Anti() JoinOption    { return JoinOption{strictness: ir.StrictnessAnti} }
func Natural() JoinOption { return JoinOption{natural: true} }

func JoinUsing(cols ...string) JoinOption {
	if len(cols) == 0 {
		return JoinOption{hasUsing: true, err: fmt.Errorf("JOIN USING requires at least one column")}
	}
	var err error
	for _, col := range cols {
		err = cmp.Or(err, ValidateIdentifier(col))
	}
	return JoinOption{using: slices.Clone(cols), hasUsing: true, err: err}
}

func withJoinOpt(opts []JoinOption, extra JoinOption) []JoinOption {
	out := make([]JoinOption, 0, len(opts)+1)
	out = append(out, extra)
	return append(out, opts...)
}

func (q Query[E]) LeftSemiJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.LeftSemiJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) LeftSemiJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinLeft, rel, on, withJoinOpt(opts, Semi()))
}
func LeftSemiJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.LeftSemiJoin(rel, on, opts...)
}
func LeftSemiJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.LeftSemiJoinScoped(rel, on, opts...)
}

func (q Query[E]) RightSemiJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.RightSemiJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) RightSemiJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinRight, rel, on, withJoinOpt(opts, Semi()))
}
func RightSemiJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.RightSemiJoin(rel, on, opts...)
}
func RightSemiJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.RightSemiJoinScoped(rel, on, opts...)
}

func (q Query[E]) LeftAntiJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.LeftAntiJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) LeftAntiJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinLeft, rel, on, withJoinOpt(opts, Anti()))
}
func LeftAntiJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.LeftAntiJoin(rel, on, opts...)
}
func LeftAntiJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.LeftAntiJoinScoped(rel, on, opts...)
}

func (q Query[E]) RightAntiJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.RightAntiJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) RightAntiJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinRight, rel, on, withJoinOpt(opts, Anti()))
}
func RightAntiJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.RightAntiJoin(rel, on, opts...)
}
func RightAntiJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.RightAntiJoinScoped(rel, on, opts...)
}

func (q Query[E]) PasteJoin(rel Relation, opts ...JoinOption) Query[E] {
	q, _ = q.PasteJoinScoped(rel, opts...)
	return q
}
func (q Query[E]) PasteJoinScoped(rel Relation, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinPaste, rel, nil, opts)
}
func PasteJoin[E Engine](q Query[E], rel Relation, opts ...JoinOption) Query[E] {
	return q.PasteJoin(rel, opts...)
}
func PasteJoinScoped[E Engine](q Query[E], rel Relation, opts ...JoinOption) (Query[E], JoinScope) {
	return q.PasteJoinScoped(rel, opts...)
}

func (q Query[E]) InnerJoinUsing(rel Relation, cols []string, opts ...JoinOption) Query[E] {
	return q.InnerJoin(rel, nil, withJoinOpt(opts, JoinUsing(cols...))...)
}
func (q Query[E]) LeftJoinUsing(rel Relation, cols []string, opts ...JoinOption) Query[E] {
	return q.LeftJoin(rel, nil, withJoinOpt(opts, JoinUsing(cols...))...)
}
func (q Query[E]) RightJoinUsing(rel Relation, cols []string, opts ...JoinOption) Query[E] {
	return q.RightJoin(rel, nil, withJoinOpt(opts, JoinUsing(cols...))...)
}
func (q Query[E]) FullJoinUsing(rel Relation, cols []string, opts ...JoinOption) Query[E] {
	return q.FullJoin(rel, nil, withJoinOpt(opts, JoinUsing(cols...))...)
}

func (q Query[E]) GroupByAll() Query[E] {
	q.plan.GroupByMode = ir.GroupByAll
	return q
}

func (q Query[E]) GroupByRollup(exprs ...AnyExpr) Query[E] {
	if len(exprs) == 0 {
		q.err = cmp.Or(q.err, fmt.Errorf("GROUP BY ROLLUP requires expressions"))
		return q
	}
	q, nodes := q.addExprs(exprs...)
	q.plan.GroupByMode = ir.GroupByRollup
	q.plan.GroupBy = slices.Concat(q.plan.GroupBy, nodes)
	return q
}

func (q Query[E]) GroupByCube(exprs ...AnyExpr) Query[E] {
	if len(exprs) == 0 {
		q.err = cmp.Or(q.err, fmt.Errorf("GROUP BY CUBE requires expressions"))
		return q
	}
	q, nodes := q.addExprs(exprs...)
	q.plan.GroupByMode = ir.GroupByCube
	q.plan.GroupBy = slices.Concat(q.plan.GroupBy, nodes)
	return q
}

func (q Query[E]) GroupByGroupingSets(sets ...[]AnyExpr) Query[E] {
	if len(sets) == 0 {
		q.err = cmp.Or(q.err, fmt.Errorf("GROUP BY GROUPING SETS requires sets"))
		return q
	}
	out := make([][]ir.ExprNode, len(sets))
	for i, set := range sets {
		var nodes []ir.ExprNode
		q, nodes = q.addExprs(set...)
		out[i] = nodes
	}
	q.plan.GroupByMode = ir.GroupByGroupingSets
	q.plan.GroupingSets = slices.Concat(q.plan.GroupingSets, out)
	return q
}

func (q Query[E]) WithRollup() Query[E] { q.plan.WithRollup = true; return q }
func (q Query[E]) WithCube() Query[E]   { q.plan.WithCube = true; return q }

// Window declares a named window clause WINDOW name AS (...).
func (q Query[E]) Window(name string, spec WindowSpec) Query[E] {
	lowered, children, err := lowerWindowSpec(spec)
	q.err = cmp.Or(q.err, ValidateIdentifier(name), err)
	for _, child := range children {
		q = q.addData(dataOf(child))
	}
	out := slices.Grow(q.plan.Windows[:len(q.plan.Windows):len(q.plan.Windows)], 1)
	out = append(out, ir.NamedWindow{Name: name, Spec: lowered})
	q.plan.Windows = out
	return q
}

// Qualify adds QUALIFY predicates evaluated after window functions.
func (q Query[E]) Qualify(predicates ...BoolExpr) Query[E] {
	q, q.plan.Qualify = q.predicates(q.plan.Qualify, predicates)
	return q
}

// OrderAllOption configures ORDER BY ALL direction and NULLS ordering.
type OrderAllOption func(*ir.SelectPlan)

func OrderAllAsc() OrderAllOption {
	return func(p *ir.SelectPlan) {
		dir := ir.OrderAsc
		p.OrderByAllDir = &dir
	}
}
func OrderAllDesc() OrderAllOption {
	return func(p *ir.SelectPlan) {
		dir := ir.OrderDesc
		p.OrderByAllDir = &dir
	}
}
func OrderAllNullsFirst() OrderAllOption {
	return func(p *ir.SelectPlan) { p.OrderByAllNulls = ir.OrderNullsFirst }
}
func OrderAllNullsLast() OrderAllOption {
	return func(p *ir.SelectPlan) { p.OrderByAllNulls = ir.OrderNullsLast }
}

func (q Query[E]) OrderByAll(opts ...OrderAllOption) Query[E] {
	q.plan.OrderByAll = true
	for _, opt := range opts {
		if opt != nil {
			opt(&q.plan)
		}
	}
	return q
}

// InterpolateItem pairs a column name with its interpolation expression in INTERPOLATE.
type InterpolateItem struct {
	Column string
	Expr   AnyExpr
}

func InterpolateAs(col string, expr AnyExpr) InterpolateItem {
	return InterpolateItem{Column: col, Expr: expr}
}

func (q Query[E]) Interpolate(items ...InterpolateItem) Query[E] {
	clause := &ir.InterpolateClause{Items: make([]ir.InterpolateExpr, len(items))}
	var refs refList
	var err error
	for i, item := range items {
		d := dataOf(item.Expr)
		err = cmp.Or(err, ValidateIdentifier(item.Column), d.err)
		refs.add(d.refs)
		clause.Items[i] = ir.InterpolateExpr{Column: item.Column, Expr: d.node}
	}
	q.interpolateRefs = refs.values
	q.interpolateErr = err
	q.plan.Interpolate = clause
	return q
}

func (q Query[E]) LimitWithTies(n uint64) Query[E] {
	return q.LimitExprWithTies(number(n))
}

func (q Query[E]) LimitExprWithTies(n AnyExpr) Query[E] {
	q.limitData = dataOf(n)
	q.plan.Limit = q.limitData.node
	q.plan.LimitWithTies = true
	return q
}

func (q Query[E]) LimitByExpr(limit AnyExpr, by ...AnyExpr) Query[E] {
	return q.limitBy(limit, false, nil, by)
}

func (q Query[E]) LimitByOffsetExpr(limit, offset AnyExpr, by ...AnyExpr) Query[E] {
	return q.limitBy(limit, true, offset, by)
}

// FetchOption configures FETCH FIRST / NEXT clauses.
type FetchOption func(*ir.FetchClause)

func FetchWithTies() FetchOption {
	return func(f *ir.FetchClause) { f.WithTies = true }
}
func FetchRowsNext() FetchOption {
	return func(f *ir.FetchClause) { f.Next = true }
}

func (q Query[E]) FetchFirst(n uint64, opts ...FetchOption) Query[E] {
	return q.FetchFirstExpr(number(n), opts...)
}

func (q Query[E]) FetchFirstExpr(n AnyExpr, opts ...FetchOption) Query[E] {
	return q.fetchExpr(n, false, opts)
}

func (q Query[E]) FetchNext(n uint64, opts ...FetchOption) Query[E] {
	return q.FetchNextExpr(number(n), opts...)
}

func (q Query[E]) FetchNextExpr(n AnyExpr, opts ...FetchOption) Query[E] {
	return q.fetchExpr(n, true, opts)
}

func (q Query[E]) fetchExpr(n AnyExpr, next bool, opts []FetchOption) Query[E] {
	q.fetchData = dataOf(n)
	clause := &ir.FetchClause{Count: q.fetchData.node, Next: next}
	for _, opt := range opts {
		if opt != nil {
			opt(clause)
		}
	}
	q.plan.Fetch = clause
	return q
}

// Format sets the top-level FORMAT clause on the SELECT query.
func (q Query[E]) Format(format string) Query[E] {
	q.err = cmp.Or(q.err, sqllex.ValidateIdentifierRole(format, "format"))
	q.plan.Format = format
	return q
}

func (q Query[E]) Union(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionBare, branches)
}
func (q Query[E]) Except(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionExceptBare, branches)
}
func (q Query[E]) ExceptAll(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionExceptAll, branches)
}
func (q Query[E]) ExceptDistinct(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionExceptDistinct, branches)
}
func (q Query[E]) Intersect(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionIntersectBare, branches)
}
func (q Query[E]) IntersectAll(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionIntersectAll, branches)
}
func (q Query[E]) IntersectDistinct(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionIntersectDistinct, branches)
}
