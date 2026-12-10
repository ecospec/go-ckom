package ckom

import (
	"cmp"
	"fmt"
	"iter"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

// AnyQuery is a SELECT plan usable in a subquery, CTE, or UNION.
type AnyQuery interface {
	irPlan() (*ir.SelectPlan, error)
}

// Relation is a source usable in FROM or JOIN.
type Relation interface {
	relationSource() (ir.TableSource, error)
}

// Query is an immutable SELECT builder with engine-checked source modifiers.
type Query[E Engine] struct {
	plan                                                           ir.SelectPlan
	err                                                            error
	refs, projectionRefs, sampleRefs, limitByRefs, interpolateRefs []ir.ColumnRef
	projectionErr, sampleErr, limitByErr, interpolateErr           error
	limitData, offsetData, fetchData                               expressionData
	autoCTE                                                        *ir.CTE
}

func planOf(q AnyQuery) (*ir.SelectPlan, error) {
	if isNil(q) {
		return nil, fmt.Errorf("missing SELECT query")
	}
	return q.irPlan()
}

func sourceOf(rel Relation) (ir.TableSource, error) {
	if isNil(rel) {
		return ir.TableSource{}, fmt.Errorf("missing relation")
	}
	return rel.relationSource()
}

func (q Query[E]) irPlan() (*ir.SelectPlan, error) {
	if err := q.buildError(); err != nil {
		return nil, err
	}
	for ref := range q.columnRefs() {
		if ref.SourceID == 0 {
			return nil, fmt.Errorf("unbound column %q", ref.Name)
		}
		if ref.Ephemeral {
			return nil, fmt.Errorf("ephemeral column %q is only available in DDL", ref.Name)
		}
		if ref.SourceID&arraySourceID != 0 && !q.hasArrayAlias(ref.Name) {
			return nil, fmt.Errorf("array column %q requires its ARRAY JOIN alias in the query", ref.Name)
		}
	}
	plan := q.plan
	if q.autoCTE != nil && !slices.ContainsFunc(plan.With, func(cte ir.CTE) bool { return cte.SourceID == q.autoCTE.SourceID }) {
		plan.With = slices.Concat(plan.With, []ir.CTE{*q.autoCTE})
	}
	if err := validateJoinProjections(&plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

func (q Query[E]) buildError() error {
	return cmp.Or(q.err, q.projectionErr, q.sampleErr, q.limitByErr, q.interpolateErr, q.limitData.err, q.offsetData.err, q.fetchData.err)
}

func (q Query[E]) columnRefs() iter.Seq[ir.ColumnRef] {
	return func(yield func(ir.ColumnRef) bool) {
		for _, group := range [][]ir.ColumnRef{q.refs, q.projectionRefs, q.sampleRefs, q.limitByRefs, q.interpolateRefs, q.limitData.refs, q.offsetData.refs, q.fetchData.refs} {
			for _, ref := range group {
				if !yield(ref) {
					return
				}
			}
		}
	}
}

func (q Query[E]) ddlProjectionPlan(id uint64, names map[string]bool) (*ir.SelectPlan, error) {
	if q.plan.From != nil {
		return q.irPlan()
	}
	if err := cmp.Or(q.buildError(), validateDDLRefs(slices.Collect(q.columnRefs()), id, names)); err != nil {
		return nil, err
	}
	return new(q.plan), nil
}

func ddlProjectionPlan(q AnyQuery, id uint64, names map[string]bool) (*ir.SelectPlan, error) {
	if p, ok := q.(interface {
		ddlProjectionPlan(uint64, map[string]bool) (*ir.SelectPlan, error)
	}); ok && !isNil(p) {
		return p.ddlProjectionPlan(id, names)
	}
	return planOf(q)
}

func fromRelation[E Engine](rel Relation) Query[E] {
	src, err := sourceOf(rel)
	return Query[E]{plan: ir.SelectPlan{From: new(src)}, err: err}
}

func From[E Engine](src TableSource[E]) Query[E] {
	if t, ok := src.(Table[E]); ok && t.source != nil {
		return Query[E]{plan: ir.SelectPlan{From: t.source}, err: t.err}
	}
	return fromRelation[E](src)
}

func Select(exprs ...AnyExpr) Query[Engine] { return (Query[Engine]{}).Select(exprs...) }

func FromSubquery(q AnyQuery, alias ...string) Query[Engine] {
	return fromRelation[Engine](AsSubquery(q, alias...))
}

func FromCTE(cte CTE, alias ...string) Query[Engine] {
	if len(alias) != 0 && (cte.alias == "" || cte.alias != alias[0]) {
		cte = cte.As(alias[0])
	}
	if len(alias) > 1 {
		cte.err = cmp.Or(cte.err, fmt.Errorf("expected at most one CTE alias"))
	}
	q := fromRelation[Engine](cte)
	q.autoCTE = cte.def
	return q
}

func FromTableFn(fn TableFunction) Query[Engine] { return fromRelation[Engine](fn) }

type Subquery struct {
	src ir.TableSource
	err error
}

func AsSubquery(q AnyQuery, alias ...string) Subquery {
	s, ok := q.(Subquery)
	if !ok {
		p, err := planOf(q)
		s = Subquery{src: ir.TableSource{Subquery: p, SourceID: nextSourceID(), Anonymous: true}, err: err}
	}
	if len(alias) != 0 && (s.src.Alias == "" || alias[0] != s.src.Alias) {
		s = s.As(alias[0])
	}
	if len(alias) > 1 {
		s.err = cmp.Or(s.err, fmt.Errorf("expected at most one subquery alias"))
	}
	return s
}

func (s Subquery) As(alias string) Subquery {
	s.src.Alias, s.src.Anonymous, s.src.SourceID = alias, false, nextSourceID()
	s.err = cmp.Or(s.err, ValidateIdentifier(alias))
	return s
}

func (s Subquery) relationSource() (ir.TableSource, error) {
	if s.src.Subquery == nil && s.err == nil {
		return s.src, fmt.Errorf("missing subquery")
	}
	return s.src, s.err
}

func (s Subquery) irPlan() (*ir.SelectPlan, error) {
	src, err := s.relationSource()
	return src.Subquery, err
}

type CTE struct {
	def   *ir.CTE
	alias string
	id    uint64
	refs  []ir.ColumnRef
	err   error
}

func NewCTE(name string, q AnyQuery) CTE { return newCTE(name, q, false) }
func NewAnonymousCTE(q AnyQuery) CTE     { return newCTE("", q, true) }

func newCTE(name string, q AnyQuery, anonymous bool) CTE {
	p, err := planOf(q)
	if !anonymous {
		err = cmp.Or(err, ValidateIdentifier(name))
	}
	id := nextSourceID()
	return CTE{def: &ir.CTE{SourceID: id, Name: name, Anonymous: anonymous, Query: p}, id: id, err: err}
}

func (c CTE) As(alias string) CTE {
	c.id, c.alias = nextSourceID(), alias
	c.err = cmp.Or(c.err, ValidateIdentifier(alias))
	return c
}

func (c CTE) relationSource() (ir.TableSource, error) {
	err := c.err
	if c.id == 0 {
		err = fmt.Errorf("missing CTE definition")
	}
	return ir.TableSource{CTE: c.def, Alias: c.alias, SourceID: c.id}, err
}

type TableFunction struct {
	src  ir.TableSource
	err  error
	refs []ir.ColumnRef
}

func NewTableFn(name string, args ...AnyExpr) TableFunction {
	var refs []ir.ColumnRef
	nodes, err := ddlExprs(args, &refs)
	err = cmp.Or(err, ValidateIdentifier(name))
	call := ir.FuncCall{Name: name, Args: nodes}
	return TableFunction{src: ir.TableSource{TableFunc: new(call), SourceID: nextSourceID()}, err: err, refs: refs}
}

func (f TableFunction) As(alias string) TableFunction {
	f.src.Alias, f.src.SourceID = alias, nextSourceID()
	f.err = cmp.Or(f.err, ValidateIdentifier(alias))
	return f
}

func (f TableFunction) relationSource() (ir.TableSource, error) {
	err := f.err
	if f.src.TableFunc == nil {
		err = cmp.Or(err, fmt.Errorf("missing table function"))
	}
	for _, c := range f.refs {
		if c.SourceID == 0 || c.Ephemeral {
			return f.src, cmp.Or(err, fmt.Errorf("invalid table function column %q", c.Name))
		}
	}
	return f.src, err
}

func sourceName(src ir.TableSource) string {
	switch {
	case src.Alias != "":
		return src.Alias
	case src.Table != nil:
		return src.Table.Name
	case src.CTE != nil:
		return src.CTE.Name
	default:
		return src.TableRef.Name
	}
}

func planProjections(p *ir.SelectPlan) []ir.Projection {
	if len(p.Projections) != 0 || p.From == nil || p.From.Table == nil {
		return p.Projections
	}
	source := *p.From
	var out []ir.Projection
	for _, col := range source.Table.Columns {
		if col.Role == ir.ColumnEphemeral {
			continue
		}
		ref := ir.ColumnRef{
			SourceID: source.SourceID, SourceName: source.Table.Name, SourceAlias: source.Alias,
			Name: col.Name, Key: col.Key, Type: col.Type, Nullable: chtype.IsNullable(col.Type),
			Computed: col.Role == ir.ColumnMaterialized || col.Role == ir.ColumnAlias,
		}
		out = append(out, ir.Projection{Expr: ref, Type: col.Type})
	}
	return out
}

func directColumn(n ir.ExprNode) (ir.ColumnRef, bool) {
	if a, ok := n.(ir.Alias); ok {
		n = a.Expr
	}
	c, ok := n.(ir.ColumnRef)
	return c, ok
}

func outputName(n ir.ExprNode) string {
	switch x := n.(type) {
	case ir.Alias:
		return x.Alias
	case ir.ColumnRef:
		return cmp.Or(x.Key, x.Name)
	default:
		return ""
	}
}

// DerivedCol references a projection by its alias or column key.
func DerivedCol[T any](src Relation, expr Expr[T]) Expr[T] {
	d := dataOf(expr)
	return derivedColumn[T](src, outputName(d.node), d.typ, d.err)
}

// DerivedColByName references a named source output with explicit fallback type metadata.
func DerivedColByName[T any](src Relation, name string, typ DataType[T]) Expr[T] {
	return derivedColumn[T](src, name, typ.desc, typ.typeError())
}

func derivedColumn[T any](rel Relation, name string, typ chtype.TypeDesc, err error) Expr[T] {
	src, sourceErr := sourceOf(rel)
	err = cmp.Or(err, sourceErr, sqllex.ValidatePath(name))
	n := ir.ColumnRef{SourceID: src.SourceID, SourceAlias: sourceName(src), Name: name}
	p := src.Subquery
	if src.CTE != nil {
		p = src.CTE.Query
	}
	if p != nil {
		columns := planProjections(p)
		i := slices.IndexFunc(columns, func(p ir.Projection) bool {
			return cmp.Or(p.Alias, p.Key, outputName(p.Expr)) == name
		})
		switch {
		case i >= 0:
			c := columns[i]
			if c.Type.Kind() != chtype.Invalid {
				typ = c.Type
			}
			if ref, ok := directColumn(c.Expr); ok {
				n.Nullable = ref.Nullable
			}
		case len(columns) > 0:
			err = cmp.Or(err, fmt.Errorf("derived source does not project %q", name))
		}
	}
	n.Type = typ
	n.Nullable = n.Nullable || chtype.IsNullable(typ)
	return expression[T]{expressionData{node: n, typ: typ, err: err, refs: []ir.ColumnRef{n}}}
}

func (q Query[E]) addData(d expressionData) Query[E] {
	q.err = cmp.Or(q.err, d.err)
	q.refs = concatRefs(q.refs, d.refs)
	return q
}

func (q Query[E]) addExprs(exprs ...AnyExpr) (Query[E], []ir.ExprNode) {
	var refs []ir.ColumnRef
	nodes, err := ddlExprs(exprs, &refs)
	q.err = cmp.Or(q.err, err)
	q.refs = concatRefs(q.refs, refs)
	return q, nodes
}

func (q Query[E]) Select(exprs ...AnyExpr) Query[E] {
	// SELECT can be replaced. Track projection references separately from clauses.
	q.plan.Projections = make([]ir.Projection, len(exprs))
	var refs refList
	var err error
	for i, expr := range exprs {
		d := dataOf(expr)
		err = cmp.Or(err, d.err)
		refs.add(d.refs)
		q.plan.Projections[i] = ir.Projection{Expr: d.node, Type: d.typ}
	}
	q.projectionRefs, q.projectionErr = refs.values, err
	return q
}

func (q Query[E]) Distinct() Query[E] { q.plan.Distinct = true; return q }

func (q Query[E]) predicates(dst []ir.ExprNode, predicates []BoolExpr) (Query[E], []ir.ExprNode) {
	dst = dst[:len(dst):len(dst)]
	var refs refList
	for _, predicate := range predicates {
		d := dataOf(predicate)
		if _, omitted := d.node.(ir.OmittedSentinel); !omitted {
			q.err = cmp.Or(q.err, d.err)
			refs.add(d.refs)
			dst = append(dst, d.node)
		}
	}
	q.refs = concatRefs(q.refs, refs.values)
	return q, dst
}

func (q Query[E]) Where(predicates ...BoolExpr) Query[E] {
	q, q.plan.Where = q.predicates(q.plan.Where, predicates)
	return q
}

func (q Query[E]) GroupBy(exprs ...AnyExpr) Query[E] {
	dst := slices.Grow(q.plan.GroupBy[:len(q.plan.GroupBy):len(q.plan.GroupBy)], len(exprs))
	for _, expr := range exprs {
		d := dataOf(expr)
		q = q.addData(d)
		dst = append(dst, d.node)
	}
	q.plan.GroupBy = dst
	return q
}

func (q Query[E]) WithTotals() Query[E] { q.plan.WithTotals = true; return q }

func (q Query[E]) Having(predicates ...BoolExpr) Query[E] {
	q, q.plan.Having = q.predicates(q.plan.Having, predicates)
	return q
}

func (q Query[E]) OrderBy(orders ...Order) Query[E] {
	out := slices.Grow(q.plan.OrderBy[:len(q.plan.OrderBy):len(q.plan.OrderBy)], len(orders))
	for _, o := range orders {
		out = append(out, o.node)
		q.err = cmp.Or(q.err, o.err)
		q = q.addData(dataOf(o.expr))
		for _, f := range o.fill {
			q = q.addData(dataOf(f))
		}
	}
	q.plan.OrderBy = out
	return q
}

func number(n uint64) Expr[uint64] { return Literal(UInt64(), n) }

func (q Query[E]) LimitBy(limit uint64, by ...AnyExpr) Query[E] {
	return q.limitBy(number(limit), false, nil, by)
}

func (q Query[E]) LimitByOffset(limit, offset uint64, by ...AnyExpr) Query[E] {
	return q.limitBy(number(limit), true, number(offset), by)
}

func (q Query[E]) limitBy(limit AnyExpr, hasOffset bool, offset AnyExpr, by []AnyExpr) Query[E] {
	var refs []ir.ColumnRef
	var err error
	limNode, err := ddlExpr(err, limit, &refs)
	var offNode ir.ExprNode
	if hasOffset {
		offNode, err = ddlExpr(err, offset, &refs)
	}
	nodes, byErr := ddlExprs(by, &refs)
	q.limitByRefs, q.limitByErr = refs, cmp.Or(err, byErr)
	q.plan.LimitBy = &ir.LimitByClause{Limit: limNode, Offset: offNode, By: nodes}
	return q
}

func (q Query[E]) Limit(n uint64) Query[E]  { return q.LimitExpr(number(n)) }
func (q Query[E]) Offset(n uint64) Query[E] { return q.OffsetExpr(number(n)) }

func (q Query[E]) LimitExpr(n AnyExpr) Query[E] {
	q.limitData = dataOf(n)
	q.plan.Limit = q.limitData.node
	return q
}
func (q Query[E]) OffsetExpr(n AnyExpr) Query[E] {
	q.offsetData = dataOf(n)
	q.plan.Offset = q.offsetData.node
	return q
}

func (q Query[E]) Settings(settings ...Setting) Query[E] {
	var refs []ir.ColumnRef
	lowered, err := lowerSettings(settings, &refs)
	q.err = cmp.Or(q.err, err)
	q.refs = concatRefs(q.refs, refs)
	q.plan.Settings = slices.Concat(q.plan.Settings, lowered)
	return q
}

func (q Query[E]) With(ctes ...CTE) Query[E] {
	out := slices.Grow(q.plan.With[:len(q.plan.With):len(q.plan.With)], len(ctes))
	for _, c := range ctes {
		if c.def == nil {
			q.err = cmp.Or(q.err, fmt.Errorf("missing CTE definition"))
		} else {
			q.err = cmp.Or(q.err, c.err)
			q.refs = concatRefs(q.refs, c.refs)
			out = append(out, *c.def)
		}
	}
	q.plan.With = out
	return q
}

func (q Query[E]) UnionAll(branches ...AnyQuery) Query[E] { return q.union(ir.UnionAll, branches) }
func (q Query[E]) UnionDistinct(branches ...AnyQuery) Query[E] {
	return q.union(ir.UnionDistinct, branches)
}

func (q Query[E]) union(kind ir.UnionKind, branches []AnyQuery) Query[E] {
	out := make([]ir.UnionBranch, len(branches))
	for i, branch := range branches {
		p, err := planOf(branch)
		q.err = cmp.Or(q.err, err)
		out[i] = ir.UnionBranch{Kind: kind, Query: p}
	}
	q.plan.Unions = slices.Concat(q.plan.Unions, out)
	return q
}

func Final[E FinalizableEngine](q Query[E]) Query[E] {
	if q.plan.From == nil {
		q.err = cmp.Or(q.err, fmt.Errorf("FINAL requires a table source"))
		return q
	}
	src := *q.plan.From
	src.Final = true
	q.plan.From = &src
	return q
}

func Prewhere[E MergeTreeFamily](q Query[E], predicates ...BoolExpr) Query[E] {
	q, q.plan.Prewhere = q.predicates(q.plan.Prewhere, predicates)
	return q
}

func Sample[E MergeTreeFamily](q Query[E], ratio float64, offset ...float64) Query[E] {
	r, o, err := sampleValues(ratio, offset)
	q.err = cmp.Or(q.err, err)
	return SampleExpr(q, r, o...)
}

func SampleExpr[E MergeTreeFamily](q Query[E], ratio AnyExpr, offset ...AnyExpr) Query[E] {
	if q.plan.From == nil {
		q.err = cmp.Or(q.err, fmt.Errorf("SAMPLE requires a table source"))
		return q
	}
	src := *q.plan.From
	var err error
	src.Sample, err = sampleClause(ratio, offset)
	q.sampleErr = err
	q.sampleRefs = dataOf(ratio).refs
	if len(offset) > 0 {
		q.sampleRefs = slices.Concat(q.sampleRefs, dataOf(offset[0]).refs)
	}
	q.plan.From = &src
	return q
}

func sampleValues(ratio float64, offset []float64) (AnyExpr, []AnyExpr, error) {
	var err error
	if ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		err = fmt.Errorf("SAMPLE ratio must be positive and finite")
	}
	out := make([]AnyExpr, len(offset))
	for i, value := range offset {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			err = cmp.Or(err, fmt.Errorf("SAMPLE offset must be nonnegative and finite"))
		}
		out[i] = Literal(Float64(), value)
	}
	return Literal(Float64(), ratio), out, err
}

func sampleClause(ratio AnyExpr, offset []AnyExpr) (*ir.SampleClause, error) {
	r := dataOf(ratio)
	out := &ir.SampleClause{Ratio: r.node}
	switch len(offset) {
	case 0:
		return out, r.err
	case 1:
		o := dataOf(offset[0])
		out.Offset = o.node
		return out, cmp.Or(r.err, o.err)
	default:
		return out, cmp.Or(r.err, fmt.Errorf("expected at most one SAMPLE offset"))
	}
}

// ModifiedTable is a table occurrence with FINAL or SAMPLE applied.
type ModifiedTable[E Engine] struct {
	TableSource[E]
	final  bool
	sample *ir.SampleClause
	err    error
}

func (s ModifiedTable[E]) relationSource() (ir.TableSource, error) {
	src, err := sourceOf(s.TableSource)
	src.Final = src.Final || s.final
	if s.sample != nil {
		src.Sample = s.sample
	}
	return src, cmp.Or(err, s.err)
}

func FinalSource[E FinalizableEngine](src TableSource[E]) ModifiedTable[E] {
	return ModifiedTable[E]{TableSource: src, final: true}
}

func SampleSource[E MergeTreeFamily](src TableSource[E], ratio float64, offset ...float64) ModifiedTable[E] {
	r, o, err := sampleValues(ratio, offset)
	s := SampleSourceExpr(src, r, o...)
	s.err = cmp.Or(err, s.err)
	return s
}

func SampleSourceExpr[E MergeTreeFamily](src TableSource[E], ratio AnyExpr, offset ...AnyExpr) ModifiedTable[E] {
	clause, err := sampleClause(ratio, offset)
	for _, expr := range append([]AnyExpr{ratio}, offset...) {
		for _, ref := range dataOf(expr).refs {
			if ref.SourceID == 0 || ref.Ephemeral {
				err = cmp.Or(err, fmt.Errorf("invalid SAMPLE column %q", ref.Name))
			}
		}
	}
	return ModifiedTable[E]{TableSource: src, sample: clause, err: err}
}

// JoinOption configures join strictness, distribution, USING columns, NATURAL, or its match marker.
type JoinOption struct {
	strictness ir.JoinStrictness
	global     bool
	natural    bool
	using      []string
	hasUsing   bool
	marker     string
	hasMarker  bool
	err        error
}

func Global() JoinOption                     { return JoinOption{global: true} }
func Any() JoinOption                        { return JoinOption{strictness: ir.StrictnessAny} }
func All() JoinOption                        { return JoinOption{strictness: ir.StrictnessAll} }
func WithMatchMarker(name string) JoinOption { return JoinOption{marker: name, hasMarker: true} }

// JoinScope identifies one relation occurrence for nullable projections.
type JoinScope struct {
	id           uint64
	name, marker string
	err          error
}

func Scope(rel Relation) JoinScope {
	src, err := sourceOf(rel)
	return JoinScope{id: src.SourceID, name: sourceName(src), err: err}
}

// MatchMarker selects the joined-row marker requested with WithMatchMarker.
func (s JoinScope) MatchMarker() NullableExpr[uint8] {
	if s.marker == "" {
		return invalidExpr[cktype.Option[uint8]](cmp.Or(s.err, fmt.Errorf("join scope has no match marker")))
	}
	typ := Nullable(UInt8()).desc
	ref := ir.ColumnRef{SourceID: s.id, SourceAlias: s.name, Name: s.marker, Type: typ, Nullable: true}
	return expression[cktype.Option[uint8]]{expressionData{node: ref, typ: typ, refs: []ir.ColumnRef{ref}, err: s.err}}
}

func (s JoinScope) IsMatched() BoolExpr { return IsNotNull(s.MatchMarker()) }

func joinedExprData(scope JoinScope, x AnyExpr) expressionData {
	d := nullableExprData(x)
	d.err = cmp.Or(d.err, scope.err)
	if scope.id == 0 || !slices.ContainsFunc(d.refs, func(ref ir.ColumnRef) bool { return ref.SourceID == scope.id }) {
		d.err = cmp.Or(d.err, fmt.Errorf("expression does not reference the join scope"))
	}
	if c, ok := directColumn(d.node); ok && c.SourceID != scope.id {
		d.err = cmp.Or(d.err, fmt.Errorf("column %q belongs to a different join scope", c.Name))
	}
	return d
}

func JoinedNullable[T any](scope JoinScope, x Expr[T]) NullableExpr[T] {
	return expression[cktype.Option[T]]{joinedExprData(scope, x)}
}
func JoinedNullablePass[T any](scope JoinScope, x NullableExpr[T]) NullableExpr[T] {
	return expression[cktype.Option[T]]{joinedExprData(scope, x)}
}
func JoinedPtr[T any](scope JoinScope, x Expr[T]) Expr[*T] {
	return expression[*T]{joinedExprData(scope, x)}
}

func (q Query[E]) join(kind ir.JoinKind, rel Relation, on BoolExpr, opts []JoinOption) (Query[E], JoinScope) {
	src, err := sourceOf(rel)
	scope := JoinScope{id: src.SourceID, name: sourceName(src), err: err}
	join := ir.JoinClause{Kind: kind, Source: src}
	hasUsing := false
	for _, option := range opts {
		err = cmp.Or(err, option.err)
		join.Global = join.Global || option.global
		join.Natural = join.Natural || option.natural
		if option.hasUsing {
			if hasUsing {
				err = cmp.Or(err, fmt.Errorf("conflicting JOIN USING options"))
			}
			hasUsing = true
			join.Using = slices.Clone(option.using)
		}
		if option.strictness != ir.StrictnessDefault {
			if join.Strictness != ir.StrictnessDefault && join.Strictness != option.strictness {
				err = cmp.Or(err, fmt.Errorf("conflicting JOIN strictness options"))
			}
			join.Strictness = option.strictness
		}
		if option.hasMarker {
			err = cmp.Or(err, ValidateIdentifier(option.marker))
			if join.MatchMarker != "" && join.MatchMarker != option.marker {
				err = cmp.Or(err, fmt.Errorf("conflicting join match markers"))
			}
			join.MatchMarker = option.marker
		}
	}
	scope.marker, scope.err = join.MatchMarker, err
	q.err = cmp.Or(q.err, err)
	needsOn := kind != ir.JoinCross && kind != ir.JoinPaste && !join.Natural && !hasUsing
	if needsOn || on != nil {
		q = q.addData(dataOf(on))
		join.On = node(on)
	}
	q.plan.Joins = slices.Concat(q.plan.Joins, []ir.JoinClause{join})
	return q, scope
}

func (q Query[E]) InnerJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.InnerJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) InnerJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinInner, rel, on, opts)
}
func InnerJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.InnerJoin(rel, on, opts...)
}
func InnerJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.InnerJoinScoped(rel, on, opts...)
}

func (q Query[E]) LeftJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.LeftJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) LeftJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinLeft, rel, on, opts)
}
func LeftJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.LeftJoin(rel, on, opts...)
}
func LeftJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.LeftJoinScoped(rel, on, opts...)
}

func (q Query[E]) RightJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.RightJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) RightJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinRight, rel, on, opts)
}
func RightJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.RightJoin(rel, on, opts...)
}
func RightJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.RightJoinScoped(rel, on, opts...)
}

func (q Query[E]) FullJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.FullJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) FullJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinFull, rel, on, opts)
}
func FullJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.FullJoin(rel, on, opts...)
}
func FullJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.FullJoinScoped(rel, on, opts...)
}

func (q Query[E]) CrossJoin(rel Relation, opts ...JoinOption) Query[E] {
	q, _ = q.CrossJoinScoped(rel, opts...)
	return q
}
func (q Query[E]) CrossJoinScoped(rel Relation, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinCross, rel, nil, opts)
}
func CrossJoin[E Engine](q Query[E], rel Relation, opts ...JoinOption) Query[E] {
	return q.CrossJoin(rel, opts...)
}
func CrossJoinScoped[E Engine](q Query[E], rel Relation, opts ...JoinOption) (Query[E], JoinScope) {
	return q.CrossJoinScoped(rel, opts...)
}

func (q Query[E]) AsofJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.AsofJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) AsofJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinAsof, rel, on, opts)
}
func AsofJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.AsofJoin(rel, on, opts...)
}
func AsofJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.AsofJoinScoped(rel, on, opts...)
}

func (q Query[E]) AsofLeftJoin(rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	q, _ = q.AsofLeftJoinScoped(rel, on, opts...)
	return q
}
func (q Query[E]) AsofLeftJoinScoped(rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.join(ir.JoinAsofLeft, rel, on, opts)
}
func AsofLeftJoin[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) Query[E] {
	return q.AsofLeftJoin(rel, on, opts...)
}
func AsofLeftJoinScoped[E Engine](q Query[E], rel Relation, on BoolExpr, opts ...JoinOption) (Query[E], JoinScope) {
	return q.AsofLeftJoinScoped(rel, on, opts...)
}

func validateJoinProjections(p *ir.SelectPlan) error {
	if len(p.Joins) == 0 || p.From == nil {
		return nil
	}
	var small [8]uint64
	nullable := small[:0]
	lastRight := -1
	for i, j := range p.Joins {
		if j.Strictness == ir.StrictnessSemi || j.Strictness == ir.StrictnessAnti {
			continue
		}
		switch j.Kind {
		case ir.JoinRight, ir.JoinFull:
			lastRight = i
		}
		switch j.Kind {
		case ir.JoinLeft, ir.JoinFull, ir.JoinAsofLeft:
			nullable = append(nullable, j.Source.SourceID)
		}
	}
	if lastRight >= 0 {
		nullable = append(nullable, p.From.SourceID)
		for _, j := range p.Joins[:lastRight] {
			nullable = append(nullable, j.Source.SourceID)
		}
	}
	for _, proj := range planProjections(p) {
		ref, ok := directColumn(proj.Expr)
		if !ok || !slices.Contains(nullable, ref.SourceID) || ref.Nullable || chtype.IsNullable(ref.Type) {
			continue
		}
		t, err := nullableType(ref.Type)
		if err == nil && t.Kind() != chtype.Invalid {
			return fmt.Errorf("projection %q comes from a nullable join source and requires JoinedNullable or JoinedPtr", ref.Name)
		}
	}
	return nil
}

func (q Query[E]) ArrayJoin(items ...AnyExpr) Query[E]     { return q.arrayJoin(false, items) }
func (q Query[E]) LeftArrayJoin(items ...AnyExpr) Query[E] { return q.arrayJoin(true, items) }

func (q Query[E]) arrayJoin(left bool, items []AnyExpr) Query[E] {
	q, nodes := q.addExprs(items...)
	q.plan.ArrayJoins = slices.Concat(q.plan.ArrayJoins, []ir.ArrayJoinClause{{Left: left, Items: nodes}})
	return q
}

// ARRAY JOIN aliases render unqualified and occupy their own source-ID space.
const arraySourceID = uint64(1) << 63

func (q Query[E]) hasArrayAlias(name string) bool {
	for _, join := range q.plan.ArrayJoins {
		for _, item := range join.Items {
			if a, ok := item.(ir.Alias); ok && a.Alias == name {
				return true
			}
		}
	}
	return false
}

// ArrayJoinElem supplies the aliased ARRAY JOIN expression and its typed output.
func ArrayJoinElem[T any](arr Expr[[]T], alias string) (AnyExpr, Col[T]) {
	d := dataOf(arr)
	err := cmp.Or(d.err, ValidateIdentifier(alias))
	typ := chtype.UnwrapValueType(d.typ).Elem()
	col := Col[T]{columnState{def: ir.ColumnDef{Name: alias, Type: typ}, ref: ir.ColumnRef{SourceID: arraySourceID | nextSourceID()}, err: err}}
	return AsAny(arr, alias), col
}

type ToSQLOption func(*sqlOptions)

type sqlOptions struct {
	compiler ir.CompilerConfig
	pretty   bool
	err      error
}

func PrettySQL() ToSQLOption { return func(cfg *sqlOptions) { cfg.pretty = true } }
func WithMaxASTDepth(n int) ToSQLOption {
	return func(cfg *sqlOptions) { cfg.compiler.MaxASTDepth = n }
}
func WithMaxParams(n int) ToSQLOption { return func(cfg *sqlOptions) { cfg.compiler.MaxParams = n } }
func WithMaxParamBytes(n int) ToSQLOption {
	return func(cfg *sqlOptions) { cfg.compiler.MaxParamBytes = n }
}
func WithCompilerSettings(settings ...Setting) ToSQLOption {
	lowered, err := lowerSettings(settings, nil)
	return func(cfg *sqlOptions) {
		cfg.compiler.CallerSettings = slices.Concat(cfg.compiler.CallerSettings, lowered)
		cfg.err = cmp.Or(cfg.err, err)
	}
}

// CompiledQuery is a SQL statement with typed parameter values and result metadata.
type CompiledQuery struct {
	Statement, Body                 string
	Params                          map[string]any
	ParamTypes                      map[string]TypeInfo
	HTTPParams                      map[string]string
	ForcedSettings, DefaultSettings map[string]any
	Metadata                        QueryMetadata
	mode                            ir.QueryMode
}

type QueryMetadata struct {
	RootSourceName, TableName string
	JoinCount                 int
	WithTotals                bool
	Joins                     []JoinInfo
	Projections               []ProjectionInfo
}

type JoinInfo struct {
	SourceID                 uint64
	SourceAlias, MatchMarker string
}

type ProjectionInfo struct {
	Key, Alias string
	Type       TypeInfo
	Column     *ColumnInfo
}

// ColumnInfo describes the source of a direct column projection.
type ColumnInfo struct {
	SourceID                           uint64
	SourceName, SourceAlias, Name, Key string
	Type                               TypeInfo
	Nullable, Computed, Ephemeral      bool
}

func (q Query[E]) ToSQL(opts ...ToSQLOption) (CompiledQuery, error) {
	return q.compileSQL(false, opts)
}

func (q Query[E]) compileSQL(count bool, opts []ToSQLOption) (CompiledQuery, error) {
	operation := "select"
	if count {
		operation = "count"
	}
	cfg := configuredSQL(opts)
	p, err := q.irPlan()
	if err = cmp.Or(err, cfg.err); err != nil {
		return CompiledQuery{}, validationError(operation, err)
	}
	compiler := ir.NewCompiler(cfg.compiler)
	var compiled ir.CompiledQuery
	if count {
		compiled, err = compiler.CompileCount(p)
	} else {
		compiled, err = compiler.CompileSelect(p)
	}
	if err != nil {
		return CompiledQuery{}, validationError(operation, err)
	}
	if cfg.pretty {
		compiled.Statement = prettySQL(compiled.Statement)
	}
	return wrapCompiledQuery(compiled), nil
}

func wrapCompiledQuery(q ir.CompiledQuery) CompiledQuery {
	out := CompiledQuery{
		Statement: q.Statement, Body: q.Body, Params: q.Params, HTTPParams: q.HTTPParams, mode: q.Mode,
		ForcedSettings: q.ForcedSettings, DefaultSettings: q.DefaultSettings,
		ParamTypes: make(map[string]TypeInfo, len(q.ParamTypes)),
	}
	for key, typ := range q.ParamTypes {
		out.ParamTypes[key] = TypeInfo{typ}
	}
	for key, value := range q.Params {
		out.Params[key] = normalizeIRValue(q.ParamTypes[key], value)
	}
	m := q.Metadata
	out.Metadata = QueryMetadata{RootSourceName: m.RootSourceName, TableName: m.TableName, JoinCount: m.JoinCount, WithTotals: m.WithTotals}
	if len(m.Joins) != 0 {
		out.Metadata.Joins = make([]JoinInfo, 0, len(m.Joins))
	}
	if len(m.Projections) != 0 {
		out.Metadata.Projections = make([]ProjectionInfo, 0, len(m.Projections))
	}
	for _, j := range m.Joins {
		out.Metadata.Joins = append(out.Metadata.Joins, JoinInfo(j))
	}
	for _, p := range m.Projections {
		info := ProjectionInfo{Key: p.Key, Alias: p.Alias, Type: TypeInfo{p.Type}}
		if c := p.Column; c != nil {
			info.Column = &ColumnInfo{
				SourceID: c.SourceID, SourceName: c.SourceName, SourceAlias: c.SourceAlias, Name: c.Name, Key: c.Key,
				Type: TypeInfo{c.Type}, Nullable: c.Nullable, Computed: c.Computed, Ephemeral: c.Ephemeral,
			}
		}
		out.Metadata.Projections = append(out.Metadata.Projections, info)
	}
	return out
}

func (q CompiledQuery) irCompiledQuery() ir.CompiledQuery {
	out := ir.CompiledQuery{
		Mode: q.mode, Statement: q.Statement, Body: q.Body, Params: q.Params, HTTPParams: q.HTTPParams,
		ForcedSettings: q.ForcedSettings, DefaultSettings: q.DefaultSettings,
		ParamTypes: make(map[string]chtype.TypeDesc, len(q.ParamTypes)),
	}
	for key, typ := range q.ParamTypes {
		out.ParamTypes[key] = typ.desc
	}
	m := q.Metadata
	out.Metadata = ir.QueryMetadata{RootSourceName: m.RootSourceName, TableName: m.TableName, JoinCount: m.JoinCount, WithTotals: m.WithTotals}
	for _, j := range m.Joins {
		out.Metadata.Joins = append(out.Metadata.Joins, ir.JoinMetadata(j))
	}
	for _, p := range m.Projections {
		info := ir.ProjectionMetadata{Key: p.Key, Alias: p.Alias, Type: p.Type.desc}
		if c := p.Column; c != nil {
			info.Column = &ir.ColumnRef{
				SourceID: c.SourceID, SourceName: c.SourceName, SourceAlias: c.SourceAlias, Name: c.Name, Key: c.Key,
				Type: c.Type.desc, Nullable: c.Nullable, Computed: c.Computed, Ephemeral: c.Ephemeral,
			}
		}
		out.Metadata.Projections = append(out.Metadata.Projections, info)
	}
	return out
}

// Keep quoted text, identifiers, and parameter declarations opaque.
const prettySingleQuote = `'(?:''|\\.|[^'\\])*'`

var prettyTokens = regexp.MustCompile(`(?s)` + prettySingleQuote +
	`|"(?:""|\\.|[^"\\])*"|` + "`(?:``|\\\\.|[^`\\\\])*`" +
	`|\{(?:` + prettySingleQuote + `|[^{}'])*\}` +
	`| ((?:GLOBAL )?(?:NATURAL )?(?:INNER|LEFT ASOF|LEFT|RIGHT|FULL|CROSS|ASOF)(?: ANY| ALL| SEMI| ANTI)? JOIN|PASTE JOIN|LEFT ARRAY JOIN|ARRAY JOIN|WITH (?:TOTALS|ROLLUP|CUBE|FILL)|FROM|PREWHERE|WHERE|GROUP BY|HAVING|WINDOW|QUALIFY|ORDER BY|INTERPOLATE|LIMIT|FETCH (?:FIRST|NEXT)|SETTINGS|(?:UNION|EXCEPT|INTERSECT)(?: ALL| DISTINCT)?|FORMAT)\b` +
	`|(--|/\*|[#$])`)

func prettySQL(statement string) string {
	isInsert := strings.HasPrefix(statement, "INSERT ")
	var b strings.Builder
	start := 0
	for _, match := range prettyTokens.FindAllStringSubmatchIndex(statement, -1) {
		// Comments and heredocs carry significant whitespace in arbitrary raw SQL.
		if match[4] != -1 {
			return statement
		}
		if match[2] == -1 {
			continue
		}
		kw := statement[match[2]:match[3]]
		if kw == "FORMAT" && isInsert {
			continue
		}
		if kw == "EXCEPT" && match[3] < len(statement) && statement[match[3]] == '(' {
			continue
		}
		b.WriteString(statement[start:match[0]])
		b.WriteByte('\n')
		start = match[2]
	}
	b.WriteString(statement[start:])
	return b.String()
}
