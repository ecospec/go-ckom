package query

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/schema"
)

var (
	nextCTESourceID atomic.Uint64
	stringDesc      = chtype.MustParse("String")
)

type AnyQuery interface {
	ast.QueryNode
	ToSQL(opts ...CompileOption) (CompiledPlan, error)
}
type CTEDef interface{ cteNode() cteSpec }
type cteSpec struct {
	Name         string
	Recursive    bool
	Materialized int // 0=default, 1=MATERIALIZED, -1=NOT MATERIALIZED
	Scalar       ast.Expr
	Query        ast.QueryNode
	SourceID     uint64
}
type TableCTE struct{ spec cteSpec }

func newTableCTE(name string, mat int, q AnyQuery) TableCTE                     { return TableCTE{spec: cteSpec{Name: name, Materialized: mat, Query: q, SourceID: nextCTESourceID.Add(1) + 1_000_000}} }
func CTE(name string, q AnyQuery) TableCTE                                      { return newTableCTE(name, 0, q) }
func MaterializedCTE(name string, q AnyQuery) TableCTE                          { return newTableCTE(name, 1, q) }
func NotMaterializedCTE(name string, q AnyQuery) TableCTE                       { return newTableCTE(name, -1, q) }
func (c TableCTE) cteNode() cteSpec                                             { return c.spec }
func (c TableCTE) RelationAST() ast.Relation                                    { return ast.Relation{SourceID: c.spec.SourceID, Name: c.spec.Name, IsCTE: true} }
func (c TableCTE) Col[T any](col expr.TypedExpr[T]) expr.Expr[T]                { return relCol(c.spec.SourceID, c.spec.Name, col) }
func (c TableCTE) ColByName[T any](name string, typ cktype.Type[T]) expr.Expr[T] { return relColByName(c.spec.SourceID, c.spec.Name, name, typ) }

func relCol[T any](sourceID uint64, source string, col expr.TypedExpr[T]) expr.Expr[T] { return expr.FromAST[T](ast.ColRef{SourceID: sourceID, Source: source, Name: exprColName(col), Type: col.TypeDesc()}, col.TypeDesc()) }
func relColByName[T any](sourceID uint64, source, name string, typ cktype.Type[T]) expr.Expr[T] {
	d, err := parseTypeDesc("query: column "+name, typ)
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return expr.FromAST[T](ast.ColRef{SourceID: sourceID, Source: source, Name: name, Type: d}, d)
}

type ScalarRef[T any] struct {
	expr.Expr[T]
	spec cteSpec
}
type RecursiveTable struct {
	spec  *cteSpec
	alias string
}
type RecursiveDef struct{ spec *cteSpec }
type recursiveBinder[Self any] interface {
	*Self
	bindRecursive(*cteSpec)
}

func ScalarCTE[T any](name string, ex expr.TypedExpr[T]) ScalarRef[T] {
	d, spec := ex.TypeDesc(), cteSpec{Name: name, Scalar: ex.ExprAST()}
	return ScalarRef[T]{Expr: expr.FromAST[T](ast.ScalarCTERef{Name: name, Type: d, Def: spec}, d), spec: spec}
}
func (s ScalarRef[T]) cteNode() cteSpec                                            { return s.spec }
func (r *RecursiveTable) bindRecursive(spec *cteSpec)                              { r.spec = spec }
func (r RecursiveTable) cteNode() cteSpec                                          { if r.spec != nil { return *r.spec }; return cteSpec{} }
func (r RecursiveTable) RelationAST() ast.Relation                                 { if r.spec == nil { return ast.Relation{} }; return ast.Relation{SourceID: r.spec.SourceID, Name: r.spec.Name, Alias: r.alias, IsCTE: true} }
func (d *RecursiveDef) Col[T any](name string, typ cktype.Type[T]) expr.Expr[T]    { return relColByName(d.spec.SourceID, d.spec.Name, name, typ) }
func RecursiveCTE[Self any, P recursiveBinder[Self]](name string, defineCols func(self *Self, d *RecursiveDef), buildBody func(self Self) AnyQuery) Self {
	spec := &cteSpec{Name: name, Recursive: true, SourceID: nextCTESourceID.Add(1) + 1_000_000}
	var self Self
	P(&self).bindRecursive(spec)
	if defineCols != nil {
		defineCols(&self, &RecursiveDef{spec: spec})
	}
	if buildBody != nil {
		spec.Query = buildBody(self)
	}
	return self
}
func ScalarSubquery[T any](q AnyQuery, typ cktype.Type[T]) expr.Expr[T] {
	d, err := parseTypeDesc("query.ScalarSubquery", typ)
	if err == nil && q == nil {
		err = fmt.Errorf("query.ScalarSubquery: subquery is nil")
	}
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err, Type: d}, d)
	}
	return expr.FromAST[T](ast.ScalarSubqueryExpr{Subquery: q, Type: d}, d)
}

func ExternalTableFromSchema[C schema.Cap](tbl schema.TableSource[C], format string, data []byte) ExternalTableSpec {
	info := tbl.TableMetaInfo()
	cols := make([]ExternalTableColumn, 0, len(info.Columns))
	for _, c := range info.Columns {
		if c.Role != schema.RoleMaterialized && c.Role != schema.RoleAlias && c.Role != schema.RoleEphemeral {
			cols = append(cols, ExternalTableColumn{Name: c.Name, Type: c.Type, TypeSQL: c.Type.Format()})
		}
	}
	return ExternalTableSpec{Name: info.Name, Format: format, Columns: cols, Data: slices.Clone(data), sourceID: info.SourceID, err: info.Err}
}
func (e ExternalTableSpec) RelationAST() ast.Relation                                     { return ast.Relation{SourceID: e.sourceID, Name: e.Name} }
func (e ExternalTableSpec) Col[T any](col expr.TypedExpr[T]) expr.Expr[T]                 { return relCol(e.sourceID, e.Name, col) }
func (e ExternalTableSpec) ColByName[T any](name string, typ cktype.Type[T]) expr.Expr[T] { return relColByName(e.sourceID, e.Name, name, typ) }

type SubqueryRef struct {
	sourceID uint64
	alias    string
	q        AnyQuery
}
type ArrayJoinItem struct {
	arr   ast.Expr
	alias string
}

func Subquery(alias string, q AnyQuery) SubqueryRef                 { return SubqueryRef{sourceID: nextCTESourceID.Add(1) + 2_000_000, alias: alias, q: q} }
func (s SubqueryRef) RelationAST() ast.Relation                     { return ast.Relation{SourceID: s.sourceID, Alias: s.alias, Subquery: s.q} }
func (s SubqueryRef) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] { return relCol(s.sourceID, s.alias, col) }
func ArrayElem[T any](arr expr.TypedExpr[[]T], alias string) (ArrayJoinItem, expr.Expr[T]) {
	elemDesc := stringDesc
	if el := chtype.UnwrapValueType(arr.TypeDesc()).Elem(); el.Valid() {
		elemDesc = el
	}
	return ArrayJoinItem{arr: arr.ExprAST(), alias: alias}, expr.FromAST[T](ast.AliasRef{Name: alias, Type: elemDesc}, elemDesc)
}

type groupModExpr struct {
	kind string
	sets [][]ast.Expr
}

func (g groupModExpr) TypeDesc() chtype.TypeDesc { return chtype.TypeDesc{} }
func (g groupModExpr) Render(rc *ast.RenderContext, b *strings.Builder) {
	b.WriteString(g.kind)
	if g.kind != "GROUPING SETS" {
		b.WriteByte('(')
		if len(g.sets) > 0 {
			ast.RenderExprList(rc, b, ", ", g.sets[0])
		}
		b.WriteByte(')')
		return
	}
	b.WriteString(" (")
	for i, set := range g.sets {
		writeComma(b, i)
		b.WriteByte('(')
		ast.RenderExprList(rc, b, ", ", set)
		b.WriteByte(')')
	}
	b.WriteByte(')')
}
func (g groupModExpr) WalkChildren(fn func(ast.Expr) bool) {
	for _, s := range g.sets {
		for _, e := range s {
			ast.Walk(e, fn)
		}
	}
}
func astFromAnyExprs(cols []expr.AnyExpr) []ast.Expr     { return appendMapped(nil, cols, expr.AnyExpr.ExprAST) }
func Rollup(cols ...expr.AnyExpr) expr.GroupItem         { return expr.NewGroupItem(groupModExpr{kind: "ROLLUP", sets: [][]ast.Expr{astFromAnyExprs(cols)}}) }
func Cube(cols ...expr.AnyExpr) expr.GroupItem           { return expr.NewGroupItem(groupModExpr{kind: "CUBE", sets: [][]ast.Expr{astFromAnyExprs(cols)}}) }
func GroupingSets(sets ...[]expr.AnyExpr) expr.GroupItem { return expr.NewGroupItem(groupModExpr{kind: "GROUPING SETS", sets: appendMapped(nil, sets, astFromAnyExprs)}) }

type InterpolateItem struct {
	col  string
	expr ast.Expr
}

func Carry(col expr.AnyExpr) InterpolateItem             { return InterpolateItem{col: exprColName(col)} }
func InterpolateAs(col, ex expr.AnyExpr) InterpolateItem { return InterpolateItem{col: exprColName(col), expr: ex.ExprAST()} }

func exprColName(ex expr.AnyExpr) string {
	if a := ex.AliasName(); a != "" {
		return a
	}
	switch n := ex.ExprAST().(type) {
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
func exprSourceID(ex expr.AnyExpr) uint64 {
	n := ex.ExprAST()
	if ae, ok := n.(ast.AliasedExpr); ok {
		n = ae.Inner
	}
	if ln, ok := n.(ast.LiftedNullExpr); ok {
		n = ln.Inner
	}
	if cr, ok := n.(ast.ColRef); ok {
		return cr.SourceID
	}
	return 0
}

type JoinOption func(*joinStep)

func Global() JoinOption { return func(j *joinStep) { j.locality = "GLOBAL" } }
func Local() JoinOption  { return func(j *joinStep) { j.locality = "LOCAL" } }
func Any() JoinOption    { return func(j *joinStep) { j.strictness = "ANY" } }
func All() JoinOption    { return func(j *joinStep) { j.strictness = "ALL" } }
func Semi() JoinOption   { return func(j *joinStep) { j.strictness = "SEMI" } }
func Anti() JoinOption   { return func(j *joinStep) { j.strictness = "ANTI" } }
func Using(cols ...expr.AnyExpr) JoinOption {
	return func(j *joinStep) {
		for _, c := range cols {
			if nm := exprColName(c); nm != "" {
				j.using = append(j.using, nm)
			}
		}
	}
}

type joinStep struct {
	isArray, leftArray             bool
	joinType, locality, strictness string
	rel                            ast.Relation
	on                             ast.Expr
	using                          []string
	arrayItems                     []ArrayJoinItem
	autoCTE                        CTEDef
}
type unionClause struct {
	op    string
	query AnyQuery
}
type namedWindow struct {
	name string
	spec ast.WindowSpecNode
}
type tailClause struct {
	orderBy                         []ast.OrderNode
	orderByAll, hasLimit, hasOffset bool
	limit, offset                   uint64
}

func (t tailClause) active() bool { return t.orderByAll || len(t.orderBy) > 0 || t.hasLimit || t.hasOffset }
func (t *tailClause) clearPage()  { t.hasLimit, t.limit, t.hasOffset, t.offset = false, 0, false, 0 }
func (t tailClause) renderOrderBy(rc *ast.RenderContext, b *strings.Builder) {
	if !t.orderByAll && len(t.orderBy) == 0 {
		return
	}
	b.WriteString(" ORDER BY ")
	if t.orderByAll {
		b.WriteString("ALL")
		return
	}
	for i, o := range t.orderBy {
		writeComma(b, i)
		o.Render(rc, b)
	}
}
func (t tailClause) renderLimitOffset(b *strings.Builder) {
	if t.hasLimit {
		b.WriteString(" LIMIT ")
		writeUint(b, t.limit)
	}
	if t.hasOffset {
		b.WriteString(" OFFSET ")
		writeUint(b, t.offset)
	}
}

type queryCore struct {
	ctes                                            []CTEDef
	distinct, groupByAll, withTotals                bool
	joinUseDefaults, hasLimitBy                     bool
	distinctOn, prewheres, wheres, groupBy, havings []ast.Expr
	qualifies, limitByCols                          []ast.Expr
	projections                                     []expr.SelectItem
	from                                            ast.Relation
	fromAutoCTE                                     CTEDef
	steps                                           []joinStep
	windows                                         []namedWindow
	interpolates                                    []InterpolateItem
	limitByCount, limitByOff                        uint64
	tail, unionTail                                 tailClause
	settings                                        []SettingKV
	externalTables                                  []ExternalTableSpec
	format                                          string
	unions                                          []unionClause
	err                                             error
}
type Builder struct{ core queryCore }
type Mod func(Builder) Builder
type Query[C schema.Cap] struct{ core queryCore }

func (c *queryCore) activeTail() *tailClause                                  { if len(c.unions) > 0 { return &c.unionTail }; return &c.tail }
func Where(preds ...expr.Bool) Mod                                            { return func(b Builder) Builder { return b.Where(preds...) } }
func OrderBy(orders ...expr.Order) Mod                                        { return func(b Builder) Builder { return b.OrderBy(orders...) } }
func Limit(n uint64) Mod                                                      { return func(b Builder) Builder { return b.Limit(n) } }
func Offset(n uint64) Mod                                                     { return func(b Builder) Builder { return b.Offset(n) } }
func Settings(kvs ...SettingKV) Mod                                           { return func(b Builder) Builder { return b.Settings(kvs...) } }
func From[C schema.Cap](src schema.TableSource[C]) Query[C]                   { return Query[C]{core: queryCore{from: src.RelationAST(), err: src.TableMetaInfo().Err}} }
func FromSubquery(sub SubqueryRef) Query[schema.CapPlain]                     { return Query[schema.CapPlain]{core: queryCore{from: sub.RelationAST()}} }
func FromExternalTable(ext ExternalTableSpec) Query[schema.CapPlain]          { return Query[schema.CapPlain]{core: queryCore{from: ext.RelationAST(), externalTables: []ExternalTableSpec{ext}, err: ext.err}} }
func FromCTE(cte interface {
	CTEDef
	ast.RelationSource
}) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{core: queryCore{from: cte.RelationAST(), fromAutoCTE: cte}}
}
func FromTableFunc(fn expr.AnyExpr, alias ...string) Query[schema.CapPlain] {
	switch {
	case fn == nil || fn.ExprAST() == nil:
		return Query[schema.CapPlain]{core: queryCore{err: fmt.Errorf("query.FromTableFunc: table function expression is nil or omitted")}}
	case len(alias) > 1:
		return Query[schema.CapPlain]{core: queryCore{err: fmt.Errorf("query.FromTableFunc: expected at most 1 alias, got %d", len(alias))}}
	}
	al := ""
	if len(alias) == 1 {
		al = alias[0]
	}
	return Query[schema.CapPlain]{core: queryCore{from: ast.Relation{SourceID: nextCTESourceID.Add(1) + 4_000_000, Alias: al, TableFunction: fn.ExprAST()}}}
}
func Final[C schema.FinalizableCap](q Query[C], _ ...struct{}) Query[C]       { q.core.from.Final = true; return q }
func Prewhere[C schema.MergeTreeCap](q Query[C], preds ...expr.Bool) Query[C] { q.core.prewheres = appendPreds(q.core.prewheres, preds); return q }

func appendSlice[T any](dst []T, more ...T) []T {
	out := make([]T, len(dst), len(dst)+len(more))
	copy(out, dst)
	return append(out, more...)
}
func appendMapped[T, U any](dst []U, items []T, fn func(T) U) []U {
	out := make([]U, len(dst), len(dst)+len(items))
	copy(out, dst)
	for _, it := range items {
		out = append(out, fn(it))
	}
	return out
}
func appendPreds(dst []ast.Expr, preds []expr.Bool) []ast.Expr {
	out := make([]ast.Expr, len(dst), len(dst)+len(preds))
	copy(out, dst)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	return out
}

func Sample[C schema.MergeTreeCap](q Query[C], ratioAndOffset ...float64) Query[C] {
	switch n := len(ratioAndOffset); {
	case n == 0 || n > 2:
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.Sample: expected 1 or 2 float64 args (ratio[, offset]), got %d", n))
	case math.IsNaN(ratioAndOffset[0]) || math.IsInf(ratioAndOffset[0], 0) || ratioAndOffset[0] <= 0:
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.Sample: ratio %v must be finite and > 0", ratioAndOffset[0]))
	case n == 2 && (math.IsNaN(ratioAndOffset[1]) || math.IsInf(ratioAndOffset[1], 0) || ratioAndOffset[1] < 0):
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.Sample: offset %v must be finite and >= 0", ratioAndOffset[1]))
	default:
		q.core.from.HasSample, q.core.from.SampleRatio = true, ratioAndOffset[0]
		if n == 2 {
			q.core.from.HasOffset, q.core.from.SampleOffset = true, ratioAndOffset[1]
		}
	}
	return q
}
func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C] { if fn == nil { return q }; return fn(q, args...) }
func (q Query[C]) PipeWhen(cond bool, fn func(Query[C]) Query[C]) Query[C]          { if !cond || fn == nil { return q }; return fn(q) }
func (q Query[C]) Apply(mods ...Mod) Query[C] {
	b := Builder(q)
	for _, m := range mods {
		if m != nil {
			b = m(b)
		}
	}
	return Query[C](b)
}

func (c queryCore) withDistinctOn(exprs ...expr.AnyExpr) queryCore {
	if len(exprs) == 0 {
		c.err = cmp.Or(c.err, fmt.Errorf("query.DistinctOn: at least one expression is required"))
		return c
	}
	out := make([]ast.Expr, len(exprs))
	for i, e := range exprs {
		if e == nil || e.ExprAST() == nil {
			c.err = cmp.Or(c.err, fmt.Errorf("query.DistinctOn: expression %d is nil or omitted", i))
			return c
		}
		out[i] = e.ExprAST()
	}
	c.distinctOn = out
	return c
}
func (c queryCore) addJoin(kind string, rel ast.RelationSource, on expr.Bool, opts ...JoinOption) queryCore {
	if ts, ok := rel.(interface{ TableMetaInfo() schema.TableInfo }); ok {
		c.err = cmp.Or(c.err, ts.TableMetaInfo().Err)
	}
	if ext, ok := rel.(ExternalTableSpec); ok {
		c.err = cmp.Or(c.err, ext.err)
		c.externalTables = appendSlice(c.externalTables, ext)
	}
	st := joinStep{joinType: kind, rel: rel.RelationAST()}
	if !on.IsOmitted() && on.ExprAST() != nil {
		st.on = on.ExprAST()
	}
	if cte, ok := rel.(CTEDef); ok {
		st.autoCTE = cte
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&st)
		}
	}
	c.steps = appendSlice(c.steps, st)
	return c
}
func (c queryCore) withGroupBy(cols ...expr.GroupItem) queryCore              { c.groupBy = appendMapped(c.groupBy, cols, expr.GroupItem.ExprAST); return c }
func (c queryCore) withOrderBy(orders ...expr.Order) queryCore                { t := c.activeTail(); t.orderBy = appendMapped(t.orderBy, orders, expr.Order.OrderAST); return c }
func (c queryCore) withLimitBy(n, off uint64, cols ...expr.AnyExpr) queryCore { c.hasLimitBy, c.limitByCount, c.limitByOff, c.limitByCols = true, n, off, astFromAnyExprs(cols); return c }
func (c queryCore) withLimit(n uint64) queryCore                              { t := c.activeTail(); t.hasLimit, t.limit = true, n; return c }
func (c queryCore) withOffset(n uint64) queryCore                             { t := c.activeTail(); t.hasOffset, t.offset = true, n; return c }
func (c queryCore) withClearPagination() queryCore { c.tail.clearPage(); c.unionTail.clearPage(); c.hasLimitBy, c.limitByCount, c.limitByOff, c.limitByCols = false, 0, 0, nil; return c }

// Query[C] fluent methods.
func (q Query[C]) With(defs ...CTEDef) Query[C]                                                   { q.core.ctes = appendSlice(q.core.ctes, defs...); return q }
func (q Query[C]) Distinct() Query[C]                                                             { q.core.distinct = true; return q }
func (q Query[C]) DistinctOn(exprs ...expr.AnyExpr) Query[C]                                      { q.core = q.core.withDistinctOn(exprs...); return q }
func (q Query[C]) Select(cols ...expr.SelectItem) Query[C]                                        { q.core.projections = appendSlice(q.core.projections, cols...); return q }
func (q Query[C]) ReplaceSelect(cols ...expr.SelectItem) Query[C]                                 { q.core.projections = slices.Clone(cols); return q }
func (q Query[C]) InnerJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C]    { q.core = q.core.addJoin("INNER", rel, on, opts...); return q }
func (q Query[C]) LeftJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C]     { q.core = q.core.addJoin("LEFT", rel, on, opts...); return q }
func (q Query[C]) RightJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C]    { q.core = q.core.addJoin("RIGHT", rel, on, opts...); return q }
func (q Query[C]) FullJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C]     { q.core = q.core.addJoin("FULL OUTER", rel, on, opts...); return q }
func (q Query[C]) CrossJoin(rel ast.RelationSource, opts ...JoinOption) Query[C]                  { q.core = q.core.addJoin("CROSS", rel, expr.Bool{}, opts...); return q }
func (q Query[C]) AsofJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C]     { q.core = q.core.addJoin("ASOF", rel, on, opts...); return q }
func (q Query[C]) AsofLeftJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] { q.core = q.core.addJoin("ASOF LEFT", rel, on, opts...); return q }
func (q Query[C]) LeftSemiJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] { q.core = q.core.addJoin("LEFT", rel, on, append([]JoinOption{Semi()}, opts...)...); return q }
func (q Query[C]) LeftAntiJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] { q.core = q.core.addJoin("LEFT", rel, on, append([]JoinOption{Anti()}, opts...)...); return q }
func (q Query[C]) PasteJoin(rel ast.RelationSource) Query[C]                                      { q.core = q.core.addJoin("PASTE", rel, expr.Bool{}); return q }
func (q Query[C]) ArrayJoin(items ...ArrayJoinItem) Query[C]                                      { q.core.steps = appendSlice(q.core.steps, joinStep{isArray: true, arrayItems: slices.Clone(items)}); return q }
func (q Query[C]) LeftArrayJoin(items ...ArrayJoinItem) Query[C]                                  { q.core.steps = appendSlice(q.core.steps, joinStep{isArray: true, leftArray: true, arrayItems: slices.Clone(items)}); return q }
func (q Query[C]) JoinUseDefaults() Query[C]                                                      { q.core.joinUseDefaults = true; return q }
func (q Query[C]) Where(preds ...expr.Bool) Query[C]                                              { q.core.wheres = appendPreds(q.core.wheres, preds); return q }
func (q Query[C]) GroupBy(cols ...expr.GroupItem) Query[C]                                        { q.core = q.core.withGroupBy(cols...); return q }
func (q Query[C]) GroupByAll() Query[C]                                                           { q.core.groupByAll = true; return q }
func (q Query[C]) WithTotals() Query[C]                                                           { q.core.withTotals = true; return q }
func (q Query[C]) Having(preds ...expr.Bool) Query[C]                                             { q.core.havings = appendPreds(q.core.havings, preds); return q }
func (q Query[C]) Window(name string, spec expr.WindowSpec) Query[C]                              { q.core.windows = appendSlice(q.core.windows, namedWindow{name: name, spec: spec.SpecAST()}); return q }
func (q Query[C]) Qualify(preds ...expr.Bool) Query[C]                                            { q.core.qualifies = appendPreds(q.core.qualifies, preds); return q }
func (q Query[C]) OrderBy(orders ...expr.Order) Query[C]                                          { q.core = q.core.withOrderBy(orders...); return q }
func (q Query[C]) OrderByAll() Query[C]                                                           { q.core.activeTail().orderByAll = true; return q }
func (q Query[C]) Interpolate(items ...InterpolateItem) Query[C]                                  { q.core.interpolates = slices.Clone(items); return q }
func (q Query[C]) LimitBy(n uint64, cols ...expr.AnyExpr) Query[C]                                { q.core = q.core.withLimitBy(n, 0, cols...); return q }
func (q Query[C]) LimitByOffset(n, off uint64, cols ...expr.AnyExpr) Query[C]                     { q.core = q.core.withLimitBy(n, off, cols...); return q }
func (q Query[C]) Limit(n uint64) Query[C]                                                        { q.core = q.core.withLimit(n); return q }
func (q Query[C]) Offset(n uint64) Query[C]                                                       { q.core = q.core.withOffset(n); return q }
func (q Query[C]) ClearPagination() Query[C]                                                      { q.core = q.core.withClearPagination(); return q }
func (q Query[C]) Settings(kvs ...SettingKV) Query[C]                                             { q.core.settings = appendSlice(q.core.settings, kvs...); return q }
func (q Query[C]) ExternalTables(exts ...ExternalTableSpec) Query[C]                              { q.core.externalTables = appendSlice(q.core.externalTables, exts...); return q }
func (q Query[C]) Format(fmtName string) Query[C]                                                 { q.core.format = fmtName; return q }
func (q Query[C]) UnionAll(other AnyQuery) Query[C]                                               { q.core.unions = appendSlice(q.core.unions, unionClause{op: " UNION ALL ", query: other}); return q }
func (q Query[C]) UnionDistinct(other AnyQuery) Query[C]                                          { q.core.unions = appendSlice(q.core.unions, unionClause{op: " UNION DISTINCT ", query: other}); return q }

// Builder fluent methods (non-generic, for query.Mod helpers).
func (b Builder) Distinct() Builder                               { b.core.distinct = true; return b }
func (b Builder) DistinctOn(exprs ...expr.AnyExpr) Builder        { b.core = b.core.withDistinctOn(exprs...); return b }
func (b Builder) Select(cols ...expr.SelectItem) Builder          { b.core.projections = appendSlice(b.core.projections, cols...); return b }
func (b Builder) ReplaceSelect(cols ...expr.SelectItem) Builder   { b.core.projections = slices.Clone(cols); return b }
func (b Builder) Where(preds ...expr.Bool) Builder                { b.core.wheres = appendPreds(b.core.wheres, preds); return b }
func (b Builder) GroupBy(cols ...expr.GroupItem) Builder          { b.core = b.core.withGroupBy(cols...); return b }
func (b Builder) GroupByAll() Builder                             { b.core.groupByAll = true; return b }
func (b Builder) WithTotals() Builder                             { b.core.withTotals = true; return b }
func (b Builder) Having(preds ...expr.Bool) Builder               { b.core.havings = appendPreds(b.core.havings, preds); return b }
func (b Builder) Qualify(preds ...expr.Bool) Builder              { b.core.qualifies = appendPreds(b.core.qualifies, preds); return b }
func (b Builder) OrderBy(orders ...expr.Order) Builder            { b.core = b.core.withOrderBy(orders...); return b }
func (b Builder) LimitBy(n uint64, cols ...expr.AnyExpr) Builder  { b.core = b.core.withLimitBy(n, 0, cols...); return b }
func (b Builder) Limit(n uint64) Builder                          { b.core = b.core.withLimit(n); return b }
func (b Builder) Offset(n uint64) Builder                         { b.core = b.core.withOffset(n); return b }
func (b Builder) ClearPagination() Builder                        { b.core = b.core.withClearPagination(); return b }
func (b Builder) Settings(kvs ...SettingKV) Builder               { b.core.settings = appendSlice(b.core.settings, kvs...); return b }
func (b Builder) ExternalTables(exts ...ExternalTableSpec) Builder { b.core.externalTables = appendSlice(b.core.externalTables, exts...); return b }
func (b Builder) JoinUseDefaults() Builder                        { b.core.joinUseDefaults = true; return b }

func (q Query[C]) ProjectionCount() int                                  { return len(q.core.projections) }
func (q Query[C]) selectItems() []expr.SelectItem                        { return q.core.projections }
func (q Query[C]) RenderQuery(rc *ast.RenderContext, b *strings.Builder) { if q.core.err != nil { rc.Fail(q.core.err); return }; q.core.render(rc, b) }

func (q Query[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if q.core.err != nil {
		return CompiledPlan{}, q.core.err
	}
	if q.core.format != "" {
		if err := sqllex.ValidateIdentifierRole(q.core.format, "format"); err != nil {
			return CompiledPlan{}, err
		}
	}
	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var meta planMeta
	rc.Extra = &meta
	var b strings.Builder
	b.Grow(256)
	q.core.render(rc, &b)
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	projs := make([]ProjectionMeta, len(q.core.projections))
	for i, p := range q.core.projections {
		td := p.TypeDesc()
		projs[i] = ProjectionMeta{Name: exprColName(p), Alias: p.AliasName(), Type: td, TypeSQL: td.Format(), Nullable: chtype.IsNullable(td), SourceID: exprSourceID(p)}
	}
	return buildPlan(rc, &b, target, CompiledPlan{
		Projections: projs, UserSettings: meta.userSettings, RequiredCaps: meta.requiredCaps,
		WithTotals: q.core.withTotals, ExternalTables: meta.externalTables,
	}, q.core.format)
}

type planMeta struct {
	externalTables []ExternalTableSpec
	extByName      map[string]ExternalTableSpec
	userSettings   []SettingKV
	settingIdx     map[string]int
	requiredCaps   DriverCapabilities
}

func externalTableEqual(a, b ExternalTableSpec) bool { return a.Name == b.Name && a.Format == b.Format && bytes.Equal(a.Data, b.Data) && slices.EqualFunc(a.Columns, b.Columns, func(x, y ExternalTableColumn) bool { return x.Name == y.Name && x.TypeSQL == y.TypeSQL }) }
func (m *planMeta) addExternalTables(exts []ExternalTableSpec) error {
	if len(exts) == 0 {
		return nil
	}
	if m.extByName == nil {
		m.extByName = make(map[string]ExternalTableSpec, len(exts))
	}
	for _, ext := range exts {
		if err := validateExternalTable(ext); err != nil {
			return err
		}
		if prev, exists := m.extByName[ext.Name]; exists {
			if !externalTableEqual(prev, ext) {
				return fmt.Errorf("query: conflicting external table definitions for %q", ext.Name)
			}
			continue
		}
		m.extByName[ext.Name] = ext
		m.externalTables = append(m.externalTables, ext)
	}
	return nil
}
func (m *planMeta) addSettings(kvs []SettingKV) error {
	if len(kvs) == 0 {
		return nil
	}
	if err := ValidateSettings(kvs); err != nil {
		return err
	}
	if m.settingIdx == nil {
		m.settingIdx = make(map[string]int, len(kvs))
	}
	for _, kv := range kvs {
		if idx, exists := m.settingIdx[kv.Key]; exists {
			m.userSettings[idx].Value = kv.Value
			continue
		}
		m.settingIdx[kv.Key] = len(m.userSettings)
		m.userSettings = append(m.userSettings, kv)
	}
	return nil
}

func writeComma(b *strings.Builder, i int)                                            { if i > 0 { b.WriteString(", ") } }
func writeIf(b *strings.Builder, cond bool, s string)                                 { if cond { b.WriteString(s) } }
func writeWord(b *strings.Builder, s string)                                          { if s != "" { b.WriteString(s); b.WriteByte(' ') } }
func writeUint(b *strings.Builder, v uint64)                                          { var buf [24]byte; b.Write(strconv.AppendUint(buf[:0], v, 10)) }
func writeAlias(rc *ast.RenderContext, b *strings.Builder, name string)               { b.WriteString(" AS "); rc.WriteIdent(b, name) }
func writeQualifiedIdent(rc *ast.RenderContext, b *strings.Builder, db, name string)  { if db != "" { rc.WriteIdent(b, db); b.WriteByte('.') }; rc.WriteIdent(b, name) }
func writeQualifiedBacktick(b *strings.Builder, db, name string) error {
	if db != "" {
		if err := sqllex.WriteQuotedBacktick(b, db); err != nil {
			return err
		}
		b.WriteByte('.')
	}
	return sqllex.WriteQuotedBacktick(b, name)
}
func checkNoDDLOnly(rc *ast.RenderContext, ex ast.Expr) {
	ast.Walk(ex, func(n ast.Expr) bool {
		if col, ok := n.(ast.ColRef); ok && col.DDLOnly {
			rc.Fail(fmt.Errorf("query: EPHEMERAL column %q cannot be selected or filtered", col.Name))
		}
		return rc.Err == nil
	})
}

func (c *queryCore) render(rc *ast.RenderContext, b *strings.Builder) {
	defer rc.SaveAliasScope()()
	if c.distinct && len(c.distinctOn) > 0 {
		rc.Fail(fmt.Errorf("query: cannot combine Distinct() and DistinctOn()"))
		return
	}
	ctes := c.validateAndCollectCTEs(rc)
	if rc.Err != nil {
		return
	}
	if len(ctes) > 0 {
		if rc.ActiveCTEs == nil {
			rc.ActiveCTEs = make(map[string]struct{}, len(ctes))
		}
		hasRec := false
		for _, cd := range ctes {
			hasRec = hasRec || cd.Recursive
			rc.ActiveCTEs[cd.Name] = struct{}{}
		}
		defer func() {
			for _, cd := range ctes {
				delete(rc.ActiveCTEs, cd.Name)
			}
		}()
		b.WriteString("WITH ")
		writeIf(b, hasRec, "RECURSIVE ")
		for i, cd := range ctes {
			writeComma(b, i)
			if cd.Scalar != nil {
				cd.Scalar.Render(rc, b)
				writeAlias(rc, b, cd.Name)
				continue
			}
			if cd.Query == nil {
				rc.Fail(fmt.Errorf("query: CTE %q has nil query body", cd.Name))
				return
			}
			rc.WriteIdent(b, cd.Name)
			b.WriteString(" AS ")
			if cd.Materialized > 0 {
				rc.ForceSetting("enable_materialized_cte", 1)
				b.WriteString("MATERIALIZED ")
			}
			b.WriteByte('(')
			cd.Query.RenderQuery(rc, b)
			b.WriteByte(')')
		}
		b.WriteByte(' ')
	}
	for _, p := range c.projections {
		rc.DeclareAlias(p.AliasName())
	}
	hasUnionTrailing := len(c.unions) > 0 && c.unionTail.active()
	writeIf(b, hasUnionTrailing, "SELECT * FROM (")

	b.WriteString("SELECT ")
	if c.distinct {
		b.WriteString("DISTINCT ")
	} else if len(c.distinctOn) > 0 {
		b.WriteString("DISTINCT ON (")
		rc.AliasMode = ast.AliasEmitInner
		ast.RenderExprList(rc, b, ", ", c.distinctOn)
		b.WriteString(") ")
	}
	if len(c.projections) == 0 {
		b.WriteByte('*')
	} else {
		rc.AliasMode = ast.AliasEmitDefinition
		for i, p := range c.projections {
			writeComma(b, i)
			p.ExprAST().Render(rc, b)
		}
	}

	rc.AliasMode = ast.AliasEmitInner
	b.WriteString(" FROM ")
	c.from.Render(rc, b)
	for _, st := range c.steps {
		if st.isArray {
			writeIf(b, st.leftArray, " LEFT")
			b.WriteString(" ARRAY JOIN ")
			for i, it := range st.arrayItems {
				writeComma(b, i)
				it.arr.Render(rc, b)
				if it.alias != "" {
					writeAlias(rc, b, it.alias)
				}
			}
			continue
		}
		b.WriteByte(' ')
		writeWord(b, st.locality)
		writeWord(b, st.strictness)
		b.WriteString(st.joinType)
		b.WriteString(" JOIN ")
		st.rel.Render(rc, b)
		if len(st.using) > 0 {
			b.WriteString(" USING (")
			for i, col := range st.using {
				writeComma(b, i)
				rc.WriteIdent(b, col)
			}
			b.WriteByte(')')
		} else if st.on != nil {
			b.WriteString(" ON ")
			st.on.Render(rc, b)
		}
	}
	renderClausePreds(rc, b, " PREWHERE ", c.prewheres)
	renderClausePreds(rc, b, " WHERE ", c.wheres)

	rc.AliasMode = ast.AliasEmitRefIfDeclared
	if c.groupByAll || len(c.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		if c.groupByAll {
			b.WriteString("ALL")
		} else {
			renderGroupByItems(rc, b, c.groupBy)
		}
		writeIf(b, c.withTotals, " WITH TOTALS")
	}
	renderClausePreds(rc, b, " HAVING ", c.havings)
	if len(c.windows) > 0 {
		b.WriteString(" WINDOW ")
		for i, w := range c.windows {
			writeComma(b, i)
			rc.WriteIdent(b, w.name)
			b.WriteString(" AS (")
			w.spec.Render(rc, b)
			b.WriteByte(')')
		}
	}
	renderClausePreds(rc, b, " QUALIFY ", c.qualifies)
	c.tail.renderOrderBy(rc, b)
	if len(c.interpolates) > 0 {
		b.WriteString(" INTERPOLATE (")
		prev := rc.UnqualifiedCols
		rc.UnqualifiedCols = true
		for i, it := range c.interpolates {
			writeComma(b, i)
			rc.WriteIdent(b, it.col)
			if it.expr != nil {
				b.WriteString(" AS ")
				it.expr.Render(rc, b)
			}
		}
		rc.UnqualifiedCols = prev
		b.WriteByte(')')
	}
	if c.hasLimitBy {
		b.WriteString(" LIMIT ")
		if c.limitByOff > 0 {
			writeUint(b, c.limitByOff)
			b.WriteString(", ")
		}
		writeUint(b, c.limitByCount)
		b.WriteString(" BY ")
		ast.RenderExprList(rc, b, ", ", c.limitByCols)
	}
	c.tail.renderLimitOffset(b)

	for _, u := range c.unions {
		if u.query == nil {
			rc.Fail(fmt.Errorf("query: %s branch is nil", strings.TrimSpace(u.op)))
			return
		}
		if len(c.projections) > 0 && u.query.ProjectionCount() > 0 && len(c.projections) != u.query.ProjectionCount() {
			rc.Fail(fmt.Errorf("query: %s branch projection count %d does not match %d", strings.TrimSpace(u.op), u.query.ProjectionCount(), len(c.projections)))
			return
		}
		b.WriteString(u.op)
		u.query.RenderQuery(rc, b)
	}
	if hasUnionTrailing {
		b.WriteByte(')')
		rc.AliasMode = ast.AliasEmitRefIfDeclared
		prev := rc.UnqualifiedCols
		rc.UnqualifiedCols = true
		c.unionTail.renderOrderBy(rc, b)
		rc.UnqualifiedCols = prev
		c.unionTail.renderLimitOffset(b)
	}
	if meta, ok := rc.Extra.(*planMeta); ok && meta != nil {
		for _, p := range c.projections {
			meta.requiredCaps |= capsFromTypeDesc(p.TypeDesc())
		}
		if c.withTotals {
			meta.requiredCaps |= CapTotals
		}
		rc.Fail(cmp.Or(meta.addExternalTables(c.externalTables), meta.addSettings(c.settings)))
	}
}

const maxExpandedGroupingSets = 1024

func renderGroupByItems(rc *ast.RenderContext, b *strings.Builder, items []ast.Expr) {
	if len(items) <= 1 || !slices.ContainsFunc(items, func(it ast.Expr) bool { _, ok := it.(groupModExpr); return ok }) {
		ast.RenderExprList(rc, b, ", ", items)
		return
	}
	acc := [][]ast.Expr{{}}
	for _, it := range items {
		factor := [][]ast.Expr{{it}}
		if gm, ok := it.(groupModExpr); ok {
			var cols []ast.Expr
			if len(gm.sets) > 0 {
				cols = gm.sets[0]
			}
			switch gm.kind {
			case "GROUPING SETS":
				factor = gm.sets
				if len(factor) == 0 {
					factor = [][]ast.Expr{{}}
				}
			case "ROLLUP":
				factor = make([][]ast.Expr, len(cols)+1)
				for i := range factor {
					factor[i] = cols[:len(cols)-i]
				}
			case "CUBE":
				if len(cols) > 10 {
					rc.Fail(fmt.Errorf("query: partial CUBE with %d columns exceeds max 10 columns", len(cols)))
					return
				}
				total := 1 << len(cols)
				factor = make([][]ast.Expr, total)
				for i := range total {
					mask := total - 1 - i
					for j, col := range cols {
						if mask&(1<<(len(cols)-1-j)) != 0 {
							factor[i] = append(factor[i], col)
						}
					}
				}
			}
		}
		if len(acc)*len(factor) > maxExpandedGroupingSets {
			rc.Fail(fmt.Errorf("query: GROUP BY expansion exceeds %d grouping sets", maxExpandedGroupingSets))
			return
		}
		next := make([][]ast.Expr, 0, len(acc)*len(factor))
		for _, prefix := range acc {
			for _, suffix := range factor {
				next = append(next, slices.Concat(prefix, suffix))
			}
		}
		acc = next
	}
	groupModExpr{kind: "GROUPING SETS", sets: acc}.Render(rc, b)
}

func renderClausePreds(rc *ast.RenderContext, b *strings.Builder, kw string, preds []ast.Expr) {
	if len(preds) == 0 {
		return
	}
	b.WriteString(kw)
	if len(preds) == 1 {
		preds[0].Render(rc, b)
		return
	}
	for i, p := range preds {
		writeIf(b, i > 0, " AND ")
		b.WriteByte('(')
		p.Render(rc, b)
		b.WriteByte(')')
	}
}

type fullJoinPair struct {
	left  map[uint64]struct{}
	right uint64
}

func isOuterJoinNullSensitive(d chtype.TypeDesc) bool {
	if chtype.IsNullable(d) {
		return false
	}
	switch chtype.UnwrapStorage(d).Kind() {
	case chtype.Array, chtype.Map, chtype.Tuple, chtype.Nested, chtype.Dynamic, chtype.Variant, chtype.JSON, chtype.Geometry:
		return false
	}
	return true
}
func ensureLeftSources(left map[uint64]string, from ast.Relation, n int) map[uint64]string {
	if left != nil {
		return left
	}
	left = make(map[uint64]string, n)
	if from.SourceID != 0 {
		left[from.SourceID] = from.RefName()
	}
	return left
}

func (c *queryCore) analyzeJoins(rc *ast.RenderContext) (nullableSources map[uint64]string, fullPairs []fullJoinPair) {
	var leftSources map[uint64]string
	hasOuterJoin := false
	for i, st := range c.steps {
		if st.isArray {
			continue
		}
		if st.on != nil && len(st.using) > 0 {
			rc.Fail(fmt.Errorf("query: JOIN on %q cannot specify both ON and USING", st.rel.RefName()))
			return nil, nil
		}
		isSemiAnti := st.strictness == "SEMI" || st.strictness == "ANTI"
		if isSemiAnti && st.joinType != "LEFT" && st.joinType != "RIGHT" {
			rc.Fail(fmt.Errorf("query: %s %s JOIN is invalid in ClickHouse (SEMI/ANTI require LEFT or RIGHT)", st.strictness, st.joinType))
			return nil, nil
		}
		isOuter := !isSemiAnti && (st.joinType == "LEFT" || st.joinType == "ASOF LEFT" || st.joinType == "RIGHT" || st.joinType == "FULL OUTER")
		hasOuterJoin = hasOuterJoin || isOuter
		if c.joinUseDefaults {
			continue
		}
		if isOuter {
			if nullableSources == nil {
				nullableSources = make(map[uint64]string, 2)
			}
			if st.joinType == "LEFT" || st.joinType == "ASOF LEFT" {
				if st.rel.SourceID != 0 {
					nullableSources[st.rel.SourceID] = st.rel.RefName()
				}
			} else {
				fullPairs = nil
				leftSources = ensureLeftSources(leftSources, c.from, len(c.steps)+1)
				if st.joinType == "FULL OUTER" && st.rel.SourceID != 0 {
					nonNullLeft := make(map[uint64]struct{}, len(leftSources))
					for id := range leftSources {
						if _, already := nullableSources[id]; !already {
							nonNullLeft[id] = struct{}{}
						}
					}
					if len(nonNullLeft) > 0 {
						fullPairs = append(fullPairs, fullJoinPair{left: nonNullLeft, right: st.rel.SourceID})
					}
					nullableSources[st.rel.SourceID] = st.rel.RefName()
				}
				maps.Copy(nullableSources, leftSources)
			}
		}
		if i < len(c.steps)-1 && st.rel.SourceID != 0 {
			leftSources = ensureLeftSources(leftSources, c.from, len(c.steps)+1)
			leftSources[st.rel.SourceID] = st.rel.RefName()
		}
	}
	if hasOuterJoin {
		if c.joinUseDefaults {
			rc.ForceSetting("join_use_nulls", 0)
		} else {
			rc.ForceSetting("join_use_nulls", 1)
		}
	}
	return nullableSources, fullPairs
}

type cteScanner struct {
	rc              *ast.RenderContext
	nullableSources map[uint64]string
	fullPairs       []fullJoinPair
	seen, visiting  map[string]bool
	out             []cteSpec
	checkNull       bool
	walkFn          func(ast.Expr) bool
}

func (s *cteScanner) addDef(d CTEDef)                                   { if d != nil { s.addCTE(d.cteNode()) } }
func (s *cteScanner) scanExprs(list []ast.Expr, checkNull bool)         { for _, e := range list { s.scan(e, checkNull) } }
func (s *cteScanner) scanOrders(list []ast.OrderNode, checkNull bool)   { for _, o := range list { s.scan(o.Expr, checkNull) } }
func (s *cteScanner) addCTE(sp cteSpec) {
	if sp.Name == "" || s.rc.Err != nil || s.seen[sp.Name] {
		return
	}
	if _, active := s.rc.ActiveCTEs[sp.Name]; active {
		return
	}
	if s.visiting[sp.Name] {
		s.rc.Fail(fmt.Errorf("query: cyclic ScalarCTE dependency involving %q", sp.Name))
		return
	}
	if sp.Scalar != nil {
		if s.visiting == nil {
			s.visiting = make(map[string]bool, 4)
		}
		s.visiting[sp.Name] = true
		s.scan(sp.Scalar, false)
		delete(s.visiting, sp.Name)
		if s.rc.Err != nil {
			return
		}
	}
	if s.seen == nil {
		s.seen = make(map[string]bool, 4)
	}
	s.seen[sp.Name] = true
	s.out = append(s.out, sp)
}
func (s *cteScanner) scan(ex ast.Expr, checkNull bool) {
	if ex == nil || s.rc.Err != nil {
		return
	}
	prev := s.checkNull
	s.checkNull = checkNull
	ast.Walk(ex, s.walkFn)
	s.checkNull = prev
}
func (s *cteScanner) visit(n ast.Expr) bool {
	if s.rc.Err != nil {
		return false
	}
	switch node := n.(type) {
	case ast.ScalarCTERef:
		if sp, ok := node.Def.(cteSpec); ok {
			s.addCTE(sp)
		}
	case ast.ColRef:
		if node.DDLOnly {
			s.rc.Fail(fmt.Errorf("query: EPHEMERAL column %q cannot be selected or filtered", node.Name))
			return false
		}
		if s.checkNull {
			if srcName, isNull := s.nullableSources[node.SourceID]; isNull && isOuterJoinNullSensitive(node.Type) {
				s.rc.Fail(fmt.Errorf("query: outer-join column %s.%s can be NULL under join_use_nulls=1; wrap with expr.IfNull / expr.Nullable / expr.Coalesce or call .JoinUseDefaults()", srcName, node.Name))
				return false
			}
		}
	case ast.LiftedNullExpr:
		if s.checkNull {
			s.scan(node.Inner, false)
			return false
		}
	case ast.UnaryExpr:
		if s.checkNull && isNullCheckOp(node.Op) {
			s.scan(node.Inner, false)
			return false
		}
	case ast.FuncExpr:
		if s.checkNull && isNullBarrierFunc(node, s.nullableSources, s.fullPairs) {
			s.scanExprs(node.Args, false)
			return false
		}
	}
	return true
}

func isNullCheckOp(op string) bool                                                                      { return op == "IS NULL" || op == "IS NOT NULL" }
func isNullBarrierFunc(fn ast.FuncExpr, nullableSources map[uint64]string, fullPairs []fullJoinPair) bool { return fn.Name == "isNull" || fn.Name == "isNotNull" || (fn.NullBarrier && isSafeNullBarrier(fn, nullableSources, fullPairs)) }

// validateAndCollectCTEs fuses join validation, CTE hoisting, DDL-only guard,
// and outer-join nullability checks into a single pass over all clause expressions.
func (c *queryCore) validateAndCollectCTEs(rc *ast.RenderContext) []cteSpec {
	nullableSources, fullPairs := c.analyzeJoins(rc)
	if rc.Err != nil {
		return nil
	}
	s := cteScanner{rc: rc, nullableSources: nullableSources, fullPairs: fullPairs}
	s.walkFn = s.visit
	for _, d := range c.ctes {
		s.addDef(d)
	}
	s.addDef(c.fromAutoCTE)
	for _, st := range c.steps {
		s.addDef(st.autoCTE)
	}
	checkNull := len(nullableSources) > 0
	s.scan(c.from.TableFunction, false)
	for _, st := range c.steps {
		s.scan(st.on, false)
		for _, it := range st.arrayItems {
			s.scan(it.arr, false)
		}
	}
	for _, p := range c.projections {
		s.scan(p.ExprAST(), checkNull)
	}
	s.scanExprs(c.prewheres, false)
	for _, list := range [6][]ast.Expr{c.distinctOn, c.wheres, c.groupBy, c.havings, c.qualifies, c.limitByCols} {
		s.scanExprs(list, checkNull)
	}
	for _, w := range c.windows {
		s.scanExprs(w.spec.PartitionBy, checkNull)
		s.scanOrders(w.spec.OrderBy, checkNull)
		for _, fb := range [2]*ast.WindowBoundNode{w.spec.FrameStart, w.spec.FrameEnd} {
			if fb != nil {
				s.scan(fb.Offset, checkNull)
			}
		}
	}
	s.scanOrders(c.tail.orderBy, checkNull)
	s.scanOrders(c.unionTail.orderBy, false)
	for _, it := range c.interpolates {
		s.scan(it.expr, checkNull)
	}
	return s.out
}

func analyzeBarrierArg(ex ast.Expr, nullableSources map[uint64]string, fullPairs []fullJoinPair) (nullableSrcs map[uint64]struct{}, intrinsicNull bool) {
	if ex == nil {
		return nil, true
	}
	ast.Walk(ex, func(n ast.Expr) bool {
		switch node := n.(type) {
		case ast.LiftedNullExpr:
			intrinsicNull = true
			return false
		case ast.UnaryExpr:
			return !isNullCheckOp(node.Op)
		case ast.FuncExpr:
			return !isNullBarrierFunc(node, nullableSources, fullPairs)
		case ast.RawTokenExpr:
			intrinsicNull = intrinsicNull || strings.EqualFold(strings.TrimSpace(node.Token), "NULL")
		case ast.ParamExpr:
			intrinsicNull = intrinsicNull || node.Value == nil || chtype.IsNullable(node.Type)
		case ast.LiteralExpr:
			intrinsicNull = intrinsicNull || node.Value == nil || chtype.IsNullable(node.Type)
		case ast.ColRef:
			if _, isNull := nullableSources[node.SourceID]; isNull && isOuterJoinNullSensitive(node.Type) {
				if nullableSrcs == nil {
					nullableSrcs = make(map[uint64]struct{}, 2)
				}
				nullableSrcs[node.SourceID] = struct{}{}
			} else if chtype.IsNullable(node.Type) {
				intrinsicNull = true
			}
		}
		return true
	})
	return nullableSrcs, intrinsicNull
}

func isSafeNullBarrier(fn ast.FuncExpr, nullableSources map[uint64]string, fullPairs []fullJoinPair) bool {
	if len(fn.Args) == 0 {
		return false
	}
	var argSrcs []map[uint64]struct{}
	for _, arg := range fn.Args {
		srcs, intr := analyzeBarrierArg(arg, nullableSources, fullPairs)
		if !intr && len(srcs) == 0 {
			return true
		}
		if len(fullPairs) > 0 && !intr && len(srcs) > 0 {
			argSrcs = append(argSrcs, srcs)
		}
	}
	for _, fp := range fullPairs {
		hasLeft, hasRight := false, false
		for _, srcs := range argSrcs {
			allLeft, allRight := true, true
			for id := range srcs {
				_, inLeft := fp.left[id]
				allLeft, allRight = allLeft && inLeft, allRight && id == fp.right
			}
			hasLeft, hasRight = hasLeft || allLeft, hasRight || allRight
		}
		if hasLeft && hasRight {
			return true
		}
	}
	return false
}
