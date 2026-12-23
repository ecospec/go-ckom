package query

import (
	"bytes"
	"fmt"
	"math"
	"slices"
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

// AnyQuery is implemented by every Query[C] so CTEs, subqueries, UNIONs, INSERT SELECT,
// and Layer 4 executors accept queries over any table capability uniformly.
type AnyQuery interface {
	ast.QueryNode
	ToSQL(opts ...CompileOption) (CompiledPlan, error)
}

// CTEDef is implemented by TableCTE, ScalarRef[T], and RecursiveTable.
type CTEDef interface {
	cteNode() cteSpec
}

type cteSpec struct {
	Name         string
	Recursive    bool
	Materialized int // 0=default, 1=MATERIALIZED, -1=NOT MATERIALIZED
	Scalar       ast.Expr
	Query        ast.QueryNode
	SourceID     uint64
}

// TableCTE is a named CTE (`name AS [MATERIALIZED | NOT MATERIALIZED] (SELECT ...)`).
type TableCTE struct {
	spec cteSpec
}

// CTE defines a named table CTE (auto-hoisted when used in FromCTE or any JOIN).
func CTE(name string, q AnyQuery) TableCTE {
	return TableCTE{spec: cteSpec{
		Name:     name,
		Query:    q,
		SourceID: nextCTESourceID.Add(1) + 1_000_000,
	}}
}

// MaterializedCTE defines a ClickHouse `name AS MATERIALIZED (SELECT ...)` CTE.
func MaterializedCTE(name string, q AnyQuery) TableCTE {
	return TableCTE{spec: cteSpec{
		Name:         name,
		Materialized: 1,
		Query:        q,
		SourceID:     nextCTESourceID.Add(1) + 1_000_000,
	}}
}

// NotMaterializedCTE defines a non-materialized ClickHouse CTE (`name AS (SELECT ...)`).
// ClickHouse CTEs are non-materialized by default and do not accept a `NOT MATERIALIZED` keyword.
func NotMaterializedCTE(name string, q AnyQuery) TableCTE {
	return TableCTE{spec: cteSpec{
		Name:         name,
		Materialized: -1,
		Query:        q,
		SourceID:     nextCTESourceID.Add(1) + 1_000_000,
	}}
}

func (c TableCTE) cteNode() cteSpec { return c.spec }

func (c TableCTE) RelationAST() ast.Relation {
	return ast.Relation{SourceID: c.spec.SourceID, Name: c.spec.Name, IsCTE: true}
}

// Col derives a typed column reference on this CTE borrowing T and TypeDesc from col.
func (c TableCTE) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] {
	name := exprColName(col)
	return expr.FromAST[T](ast.ColRef{
		SourceID: c.spec.SourceID,
		Source:   c.spec.Name,
		Name:     name,
		Type:     col.TypeDesc(),
	}, col.TypeDesc())
}

// ColByName derives a typed column reference on this CTE by explicit name and type.
func (c TableCTE) ColByName[T any](name string, typ cktype.Type[T]) expr.Expr[T] {
	d, err := chtype.Parse(typ.SQL())
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return expr.FromAST[T](ast.ColRef{
		SourceID: c.spec.SourceID,
		Source:   c.spec.Name,
		Name:     name,
		Type:     d,
	}, d)
}

// ScalarRef represents a ClickHouse scalar CTE (`WITH expr AS name`) that is BOTH
// a CTEDef AND an auto-hoisting typed expr.Expr[T].
type ScalarRef[T any] struct {
	expr.Expr[T]
	spec cteSpec
}

// ScalarCTE defines a ClickHouse scalar CTE (`WITH expr AS name`) auto-hoisted
// whenever referenced in SELECT/WHERE/HAVING/GROUP BY/ORDER BY/etc.
func ScalarCTE[T any](name string, ex expr.TypedExpr[T]) ScalarRef[T] {
	d := ex.TypeDesc()
	spec := cteSpec{Name: name, Scalar: ex.ExprAST()}
	return ScalarRef[T]{
		Expr: expr.FromAST[T](ast.ScalarCTERef{Name: name, Type: d, Def: spec}, d),
		spec: spec,
	}
}

func (s ScalarRef[T]) cteNode() cteSpec { return s.spec }

// RecursiveTable is embedded in user-defined recursive CTE structs so RecursiveCTE
// binds the handle automatically via pointer promotion — ZERO `self.Handle()` boilerplate.
type RecursiveTable struct {
	spec  *cteSpec
	alias string
}

func (r *RecursiveTable) bindRecursive(spec *cteSpec) { r.spec = spec }

func (r RecursiveTable) cteNode() cteSpec {
	if r.spec == nil {
		return cteSpec{}
	}
	return *r.spec
}

func (r RecursiveTable) RelationAST() ast.Relation {
	if r.spec == nil {
		return ast.Relation{}
	}
	return ast.Relation{
		SourceID: r.spec.SourceID,
		Name:     r.spec.Name,
		Alias:    r.alias,
		IsCTE:    true,
	}
}

// RecursiveDef constructs typed forward column references inside query.RecursiveCTE.
type RecursiveDef struct {
	spec *cteSpec
}

// Col declares a typed forward column on the recursive CTE using Go 1.27 method inference.
func (d *RecursiveDef) Col[T any](name string, typ cktype.Type[T]) expr.Expr[T] {
	dType, err := chtype.Parse(typ.SQL())
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return expr.FromAST[T](ast.ColRef{
		SourceID: d.spec.SourceID,
		Source:   d.spec.Name,
		Name:     name,
		Type:     dType,
	}, dType)
}

type recursiveBinder[Self any] interface {
	*Self
	bindRecursive(*cteSpec)
}

// RecursiveCTE builds a ClickHouse `WITH RECURSIVE name AS (base UNION ALL step)`
// with a pointer-promoted auto-bound struct handle (NO self.Handle(), NO dummy Memory table).
func RecursiveCTE[Self any, P recursiveBinder[Self]](
	name string,
	defineCols func(self *Self, d *RecursiveDef),
	buildBody func(self Self) AnyQuery,
) Self {
	spec := &cteSpec{
		Name:      name,
		Recursive: true,
		SourceID:  nextCTESourceID.Add(1) + 1_000_000,
	}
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

// ScalarSubquery wraps a single-column SELECT query as a typed scalar expression `(SELECT ...)`.
// Pairs seamlessly with query.ScalarCTE to hoist `(SELECT ...) AS name` into WITH.
func ScalarSubquery[T any](q AnyQuery, typ cktype.Type[T]) expr.Expr[T] {
	if !typ.Valid() {
		return expr.FromAST[T](ast.ErrExpr{Err: fmt.Errorf("query.ScalarSubquery: empty ClickHouse type descriptor")}, chtype.TypeDesc{})
	}
	d, err := chtype.Parse(typ.SQL())
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: fmt.Errorf("query.ScalarSubquery: %w", err)}, chtype.TypeDesc{})
	}
	if q == nil {
		return expr.FromAST[T](ast.ErrExpr{Err: fmt.Errorf("query.ScalarSubquery: subquery is nil"), Type: d}, d)
	}
	return expr.FromAST[T](ast.ScalarSubqueryExpr{Subquery: q, Type: d}, d)
}

// ExternalTableFromSchema derives an ExternalTableSpec from a declared schema table,
// preserving its SourceID so columns from tbl and ext.Col(...) work seamlessly in queries and joins.
func ExternalTableFromSchema[C schema.Cap](tbl schema.TableSource[C], format string, data []byte) ExternalTableSpec {
	info := tbl.TableMetaInfo()
	cols := make([]ExternalTableColumn, 0, len(info.Columns))
	for _, c := range info.Columns {
		if c.Role == schema.RoleMaterialized || c.Role == schema.RoleAlias || c.Role == schema.RoleEphemeral {
			continue
		}
		cols = append(cols, ExternalTableColumn{
			Name:    c.Name,
			Type:    c.Type,
			TypeSQL: c.Type.Format(),
		})
	}
	return ExternalTableSpec{
		Name:     info.Name,
		Format:   format,
		Columns:  cols,
		Data:     slices.Clone(data),
		sourceID: info.SourceID,
		err:      info.Err,
	}
}

// RelationAST implements ast.RelationSource so ExternalTableSpec can be passed directly
// to FromExternalTable or any JOIN method.
func (e ExternalTableSpec) RelationAST() ast.Relation {
	return ast.Relation{
		SourceID: e.sourceID,
		Name:     e.Name,
	}
}

// Col derives a typed column reference on this external table borrowing T and TypeDesc from col.
func (e ExternalTableSpec) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] {
	name := exprColName(col)
	return expr.FromAST[T](ast.ColRef{
		SourceID: e.sourceID,
		Source:   e.Name,
		Name:     name,
		Type:     col.TypeDesc(),
	}, col.TypeDesc())
}

// ColByName derives a typed column reference on this external table by explicit name and type.
func (e ExternalTableSpec) ColByName[T any](name string, typ cktype.Type[T]) expr.Expr[T] {
	if !typ.Valid() {
		return expr.FromAST[T](ast.ErrExpr{Err: fmt.Errorf("query.ExternalTableSpec.ColByName(%q): empty ClickHouse type descriptor", name)}, chtype.TypeDesc{})
	}
	d, err := chtype.Parse(typ.SQL())
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return expr.FromAST[T](ast.ColRef{
		SourceID: e.sourceID,
		Source:   e.Name,
		Name:     name,
		Type:     d,
	}, d)
}

// SubqueryRef wraps a SELECT query as an aliased FROM/JOIN relation.
type SubqueryRef struct {
	sourceID uint64
	alias    string
	q        AnyQuery
}

// Subquery creates a named subquery relation `(SELECT ...) AS alias`.
func Subquery(alias string, q AnyQuery) SubqueryRef {
	return SubqueryRef{
		sourceID: nextCTESourceID.Add(1) + 2_000_000,
		alias:    alias,
		q:        q,
	}
}

func (s SubqueryRef) RelationAST() ast.Relation {
	return ast.Relation{SourceID: s.sourceID, Alias: s.alias, Subquery: s.q}
}

func (s SubqueryRef) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] {
	name := exprColName(col)
	return expr.FromAST[T](ast.ColRef{
		SourceID: s.sourceID,
		Source:   s.alias,
		Name:     name,
		Type:     col.TypeDesc(),
	}, col.TypeDesc())
}

// ArrayJoinItem binds an array expression and its element alias for ARRAY JOIN.
type ArrayJoinItem struct {
	arr   ast.Expr
	alias string
}

// ArrayElem binds `arr AS alias` and returns the item plus a typed Expr[T] element ref.
func ArrayElem[T any](arr expr.TypedExpr[[]T], alias string) (ArrayJoinItem, expr.Expr[T]) {
	elemDesc := stringDesc
	if el := chtype.UnwrapValueType(arr.TypeDesc()).Elem(); el.Valid() {
		elemDesc = el
	}
	item := ArrayJoinItem{arr: arr.ExprAST(), alias: alias}
	ref := expr.FromAST[T](ast.AliasRef{Name: alias, Type: elemDesc}, elemDesc)
	return item, ref
}

type groupModExpr struct {
	kind string
	sets [][]ast.Expr
}

func (g groupModExpr) Render(rc *ast.RenderContext, b *strings.Builder) {
	b.WriteString(g.kind)
	if g.kind == "GROUPING SETS" {
		b.WriteString(" (")
	} else {
		b.WriteByte('(')
	}
	if g.kind == "GROUPING SETS" {
		for i, set := range g.sets {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteByte('(')
			for j, e := range set {
				if j > 0 {
					b.WriteString(", ")
				}
				e.Render(rc, b)
			}
			b.WriteByte(')')
		}
	} else if len(g.sets) > 0 {
		for i, e := range g.sets[0] {
			if i > 0 {
				b.WriteString(", ")
			}
			e.Render(rc, b)
		}
	}
	b.WriteByte(')')
}
func (g groupModExpr) TypeDesc() chtype.TypeDesc { return chtype.TypeDesc{} }
func (g groupModExpr) Walk(fn func(ast.Expr) bool) {
	if fn(g) {
		for _, s := range g.sets {
			for _, e := range s {
				e.Walk(fn)
			}
		}
	}
}

// Rollup emits `ROLLUP(cols...)` composable inside GroupBy (supports partial ROLLUP).
func Rollup(cols ...expr.AnyExpr) expr.GroupItem {
	nodes := make([]ast.Expr, len(cols))
	for i, c := range cols {
		nodes[i] = c.ExprAST()
	}
	return expr.NewGroupItem(groupModExpr{kind: "ROLLUP", sets: [][]ast.Expr{nodes}})
}

// Cube emits `CUBE(cols...)` composable inside GroupBy.
func Cube(cols ...expr.AnyExpr) expr.GroupItem {
	nodes := make([]ast.Expr, len(cols))
	for i, c := range cols {
		nodes[i] = c.ExprAST()
	}
	return expr.NewGroupItem(groupModExpr{kind: "CUBE", sets: [][]ast.Expr{nodes}})
}

// GroupingSets emits `GROUPING SETS ((...), (...))`.
func GroupingSets(sets ...[]expr.AnyExpr) expr.GroupItem {
	out := make([][]ast.Expr, len(sets))
	for i, s := range sets {
		out[i] = make([]ast.Expr, len(s))
		for j, e := range s {
			out[i][j] = e.ExprAST()
		}
	}
	return expr.NewGroupItem(groupModExpr{kind: "GROUPING SETS", sets: out})
}

// InterpolateItem represents one entry inside `INTERPOLATE (...)`:
// either bare LOCF carry-forward `Carry(col)` or `InterpolateAs(col, ex)`.
type InterpolateItem struct {
	col  string
	expr ast.Expr // nil => bare carry-forward `INTERPOLATE (col)`
}

// Carry produces bare `col` carry-forward (LOCF) inside `INTERPOLATE (...)`.
func Carry(col expr.AnyExpr) InterpolateItem {
	return InterpolateItem{col: exprColName(col)}
}

// InterpolateAs produces `col AS ex` inside `INTERPOLATE (...)`.
func InterpolateAs(col expr.AnyExpr, ex expr.AnyExpr) InterpolateItem {
	return InterpolateItem{col: exprColName(col), expr: ex.ExprAST()}
}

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
	switch n := ex.ExprAST().(type) {
	case ast.ColRef:
		return n.SourceID
	case ast.AliasedExpr:
		if cr, ok := n.Inner.(ast.ColRef); ok {
			return cr.SourceID
		}
		if ln, ok := n.Inner.(ast.LiftedNullExpr); ok {
			if cr, ok := ln.Inner.(ast.ColRef); ok {
				return cr.SourceID
			}
		}
	case ast.LiftedNullExpr:
		if cr, ok := n.Inner.(ast.ColRef); ok {
			return cr.SourceID
		}
	}
	return 0
}

// JoinOption configures ClickHouse JOIN modifiers (GLOBAL, LOCAL, ANY, ALL, SEMI, ANTI, USING).
type JoinOption func(*joinStep)

func Global() JoinOption { return func(j *joinStep) { j.locality = "GLOBAL" } }
func Local() JoinOption  { return func(j *joinStep) { j.locality = "LOCAL" } }
func Any() JoinOption    { return func(j *joinStep) { j.strictness = "ANY" } }
func All() JoinOption    { return func(j *joinStep) { j.strictness = "ALL" } }
func Semi() JoinOption   { return func(j *joinStep) { j.strictness = "SEMI" } }
func Anti() JoinOption   { return func(j *joinStep) { j.strictness = "ANTI" } }

// Using configures `USING (col1, col2, ...)` instead of `ON ...`.
func Using(cols ...expr.AnyExpr) JoinOption {
	return func(j *joinStep) {
		for _, c := range cols {
			if nm := exprColName(c); nm != "" {
				j.using = append(j.using, nm)
			}
		}
	}
}

type tableStepKind uint8

const (
	stepJoin tableStepKind = iota + 1
	stepArrayJoin
)

type joinStep struct {
	kind       tableStepKind
	joinType   string // "INNER", "LEFT", "RIGHT", "FULL OUTER", "CROSS", "ASOF", "ASOF LEFT", "PASTE"
	locality   string // "GLOBAL", "LOCAL"
	strictness string // "ANY", "ALL", "SEMI", "ANTI"
	rel        ast.Relation
	on         ast.Expr
	using      []string
	leftArray  bool
	arrayItems []ArrayJoinItem
	autoCTE    CTEDef
}

type unionClause struct {
	op    string
	query AnyQuery
}

type namedWindow struct {
	name string
	spec ast.WindowSpecNode
}

type queryCore struct {
	ctes            []CTEDef
	distinct        bool
	distinctOn      []ast.Expr
	projections     []expr.SelectItem
	from            ast.Relation
	fromAutoCTE     CTEDef
	steps           []joinStep
	joinUseDefaults bool
	prewheres       []ast.Expr
	wheres          []ast.Expr
	groupBy         []ast.Expr
	groupByAll      bool
	withTotals      bool
	havings         []ast.Expr
	windows         []namedWindow
	qualifies       []ast.Expr
	orderBy         []ast.OrderNode
	orderByAll      bool
	interpolates    []InterpolateItem
	hasLimitBy      bool
	limitByCount    uint64
	limitByOff      uint64
	limitByCols     []ast.Expr
	hasLimit        bool
	limit           uint64
	hasOffset       bool
	offset          uint64
	settings        []SettingKV
	externalTables  []ExternalTableSpec
	format          string
	unions          []unionClause
	unionOrderBy    []ast.OrderNode
	unionOrderByAll bool
	unionHasLimit   bool
	unionLimit      uint64
	unionHasOffset  bool
	unionOffset     uint64
	err             error
}

// Builder is the non-generic immutable query view passed to reusable query.Mod helpers
// so shared tenant scopes, pagination, and settings work across any table capability.
type Builder struct {
	core queryCore
}

// Mod is a non-generic reusable query modifier applied via Query[C].Apply(mods...).
type Mod func(Builder) Builder

// Built-in Mod constructors for ergonomic cross-engine composition via Query[C].Apply(...).

func Where(preds ...expr.Bool) Mod     { return func(b Builder) Builder { return b.Where(preds...) } }
func OrderBy(orders ...expr.Order) Mod { return func(b Builder) Builder { return b.OrderBy(orders...) } }
func Limit(n uint64) Mod               { return func(b Builder) Builder { return b.Limit(n) } }
func Offset(n uint64) Mod              { return func(b Builder) Builder { return b.Offset(n) } }
func Settings(kvs ...SettingKV) Mod    { return func(b Builder) Builder { return b.Settings(kvs...) } }

// Query is the immutable, stateless ClickHouse SELECT query builder parameterized by
// capability tag C (CapPlain | CapMergeTree | CapFinalizable).
type Query[C schema.Cap] struct {
	core queryCore
}

// From starts an immutable SELECT query from a typed schema.Table or ModifiedTable.
func From[C schema.Cap](src schema.TableSource[C]) Query[C] {
	info := src.TableMetaInfo()
	return Query[C]{
		core: queryCore{
			from: src.RelationAST(),
			err:  info.Err,
		},
	}
}

// FromCTE starts a SELECT query from a TableCTE or RecursiveTable (auto-hoisting into WITH).
func FromCTE(cte interface {
	CTEDef
	ast.RelationSource
}) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{
		core: queryCore{
			from:        cte.RelationAST(),
			fromAutoCTE: cte,
		},
	}
}

// FromSubquery starts a SELECT query from an aliased SubqueryRef.
func FromSubquery(sub SubqueryRef) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{core: queryCore{from: sub.RelationAST()}}
}

// FromExternalTable starts a SELECT query from an ExternalTableSpec and auto-attaches it to the plan.
func FromExternalTable(ext ExternalTableSpec) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{
		core: queryCore{
			from:           ext.RelationAST(),
			externalTables: []ExternalTableSpec{ext},
			err:            ext.err,
		},
	}
}

// FromTableFunc starts a SELECT query from a ClickHouse table function expression
// (e.g. numbers(N), generateRandom(...), clusterAllReplicas(...)) with an optional alias.
func FromTableFunc(fn expr.AnyExpr, alias ...string) Query[schema.CapPlain] {
	if fn == nil || fn.ExprAST() == nil {
		return Query[schema.CapPlain]{core: queryCore{err: fmt.Errorf("query.FromTableFunc: table function expression is nil or omitted")}}
	}
	if len(alias) > 1 {
		return Query[schema.CapPlain]{core: queryCore{err: fmt.Errorf("query.FromTableFunc: expected at most 1 alias, got %d", len(alias))}}
	}
	al := ""
	if len(alias) == 1 {
		al = alias[0]
	}
	return Query[schema.CapPlain]{
		core: queryCore{
			from: ast.Relation{
				SourceID:      nextCTESourceID.Add(1) + 4_000_000,
				Alias:         al,
				TableFunction: fn.ExprAST(),
			},
		},
	}
}

// Engine-capability-gated pipe functions for Query[C].Pipe.

// Final attaches `FINAL` to a Query over any FinalizableCap table (Replacing/Aggregating/
// Collapsing/Coalescing/SharedReplacing/Distributed[CapFinalizable]).
// Rejects plain MergeTree, Distributed(MergeTree), and Memory at compile time.
func Final[C schema.FinalizableCap](q Query[C], _ ...struct{}) Query[C] {
	q.core.from.Final = true
	return q
}

// Prewhere attaches `PREWHERE` predicates to a Query over any MergeTreeCap table.
// Rejects Memory/View/CapPlain tables at compile time.
func Prewhere[C schema.MergeTreeCap](q Query[C], preds ...expr.Bool) Query[C] {
	out := append([]ast.Expr(nil), q.core.prewheres...)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	q.core.prewheres = out
	return q
}

// Sample attaches `SAMPLE ratio [OFFSET offset]` to a Query over any MergeTreeCap table.
// Rejects Memory/View/CapPlain tables at compile time.
func Sample[C schema.MergeTreeCap](q Query[C], ratioAndOffset ...float64) Query[C] {
	if len(ratioAndOffset) == 0 || len(ratioAndOffset) > 2 {
		if q.core.err == nil {
			q.core.err = fmt.Errorf("query.Sample: expected 1 or 2 float64 args (ratio[, offset]), got %d", len(ratioAndOffset))
		}
		return q
	}
	ratio := ratioAndOffset[0]
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 {
		if q.core.err == nil {
			q.core.err = fmt.Errorf("query.Sample: ratio %v must be finite and > 0", ratio)
		}
		return q
	}
	q.core.from.HasSample = true
	q.core.from.SampleRatio = ratio
	if len(ratioAndOffset) == 2 {
		off := ratioAndOffset[1]
		if math.IsNaN(off) || math.IsInf(off, 0) || off < 0 {
			if q.core.err == nil {
				q.core.err = fmt.Errorf("query.Sample: offset %v must be finite and >= 0", off)
			}
			return q
		}
		q.core.from.HasOffset = true
		q.core.from.SampleOffset = off
	}
	return q
}

// Pipe applies a capability-checked query modifier left-to-right via Go 1.27 generic method:
//
//	q.Pipe(query.Final).Pipe(query.Prewhere, p1, p2).Pipe(query.Sample, 0.1, 0.5)
func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C] {
	if fn == nil {
		return q
	}
	return fn(q, args...)
}

// PipeWhen lazily evaluates fn(q) only when cond is true, preventing eager
// nil-pointer dereference bugs inside conditional pipeline branches.
func (q Query[C]) PipeWhen(cond bool, fn func(Query[C]) Query[C]) Query[C] {
	if !cond || fn == nil {
		return q
	}
	return fn(q)
}

// Apply invokes non-generic reusable query.Mod helpers left-to-right while preserving Query[C].
func (q Query[C]) Apply(mods ...Mod) Query[C] {
	b := Builder(q)
	for _, m := range mods {
		if m != nil {
			b = m(b)
		}
	}
	return Query[C](b)
}

// Shared immutable clause mutators on queryCore.

func (c queryCore) withCTEs(defs ...CTEDef) queryCore {
	out := append([]CTEDef(nil), c.ctes...)
	out = append(out, defs...)
	c.ctes = out
	return c
}

func (c queryCore) withDistinct() queryCore { c.distinct = true; return c }

func (c queryCore) withDistinctOn(exprs ...expr.AnyExpr) queryCore {
	if len(exprs) == 0 {
		if c.err == nil {
			c.err = fmt.Errorf("query.DistinctOn: at least one expression is required")
		}
		return c
	}
	out := make([]ast.Expr, len(exprs))
	for i, e := range exprs {
		if e == nil || e.ExprAST() == nil {
			if c.err == nil {
				c.err = fmt.Errorf("query.DistinctOn: expression %d is nil or omitted", i)
			}
			return c
		}
		out[i] = e.ExprAST()
	}
	c.distinctOn = out
	return c
}

func (c queryCore) withSelect(cols ...expr.SelectItem) queryCore {
	out := append([]expr.SelectItem(nil), c.projections...)
	out = append(out, cols...)
	c.projections = out
	return c
}

func (c queryCore) withReplaceSelect(cols ...expr.SelectItem) queryCore {
	c.projections = append([]expr.SelectItem(nil), cols...)
	return c
}

func (c queryCore) addJoin(kind string, rel ast.RelationSource, on expr.Bool, opts ...JoinOption) queryCore {
	if ts, ok := rel.(interface{ TableMetaInfo() schema.TableInfo }); ok {
		if infoErr := ts.TableMetaInfo().Err; infoErr != nil && c.err == nil {
			c.err = infoErr
		}
	}
	if ext, ok := rel.(ExternalTableSpec); ok {
		if ext.err != nil && c.err == nil {
			c.err = ext.err
		}
		c = c.withExternalTables(ext)
	}
	st := joinStep{kind: stepJoin, joinType: kind, rel: rel.RelationAST()}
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
	out := append([]joinStep(nil), c.steps...)
	out = append(out, st)
	c.steps = out
	return c
}

func (c queryCore) addArrayJoin(left bool, items ...ArrayJoinItem) queryCore {
	out := append([]joinStep(nil), c.steps...)
	out = append(out, joinStep{kind: stepArrayJoin, leftArray: left, arrayItems: append([]ArrayJoinItem(nil), items...)})
	c.steps = out
	return c
}

func (c queryCore) withJoinUseDefaults() queryCore { c.joinUseDefaults = true; return c }

func (c queryCore) withWhere(preds ...expr.Bool) queryCore {
	out := append([]ast.Expr(nil), c.wheres...)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	c.wheres = out
	return c
}

func (c queryCore) withGroupBy(cols ...expr.GroupItem) queryCore {
	out := append([]ast.Expr(nil), c.groupBy...)
	for _, g := range cols {
		out = append(out, g.ExprAST())
	}
	c.groupBy = out
	return c
}

func (c queryCore) withGroupByAll() queryCore     { c.groupByAll = true; return c }
func (c queryCore) withTotalsClause() queryCore   { c.withTotals = true; return c }

func (c queryCore) withHaving(preds ...expr.Bool) queryCore {
	out := append([]ast.Expr(nil), c.havings...)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	c.havings = out
	return c
}

func (c queryCore) withWindow(name string, spec expr.WindowSpec) queryCore {
	out := append([]namedWindow(nil), c.windows...)
	out = append(out, namedWindow{name: name, spec: spec.SpecAST()})
	c.windows = out
	return c
}

func (c queryCore) withQualify(preds ...expr.Bool) queryCore {
	out := append([]ast.Expr(nil), c.qualifies...)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	c.qualifies = out
	return c
}

func (c queryCore) withOrderBy(orders ...expr.Order) queryCore {
	if len(c.unions) > 0 {
		out := append([]ast.OrderNode(nil), c.unionOrderBy...)
		for _, o := range orders {
			out = append(out, o.OrderAST())
		}
		c.unionOrderBy = out
		return c
	}
	out := append([]ast.OrderNode(nil), c.orderBy...)
	for _, o := range orders {
		out = append(out, o.OrderAST())
	}
	c.orderBy = out
	return c
}

func (c queryCore) withOrderByAll() queryCore {
	if len(c.unions) > 0 {
		c.unionOrderByAll = true
		return c
	}
	c.orderByAll = true
	return c
}

func (c queryCore) withInterpolate(items ...InterpolateItem) queryCore {
	c.interpolates = append([]InterpolateItem(nil), items...)
	return c
}

func (c queryCore) withLimitBy(n, off uint64, cols ...expr.AnyExpr) queryCore {
	c.hasLimitBy = true
	c.limitByCount = n
	c.limitByOff = off
	out := make([]ast.Expr, len(cols))
	for i, col := range cols {
		out[i] = col.ExprAST()
	}
	c.limitByCols = out
	return c
}

func (c queryCore) withLimit(n uint64) queryCore {
	if len(c.unions) > 0 {
		c.unionHasLimit = true
		c.unionLimit = n
		return c
	}
	c.hasLimit = true
	c.limit = n
	return c
}

func (c queryCore) withOffset(n uint64) queryCore {
	if len(c.unions) > 0 {
		c.unionHasOffset = true
		c.unionOffset = n
		return c
	}
	c.hasOffset = true
	c.offset = n
	return c
}

func (c queryCore) withClearPagination() queryCore {
	c.hasLimit = false
	c.limit = 0
	c.hasOffset = false
	c.offset = 0
	c.hasLimitBy = false
	c.limitByCount = 0
	c.limitByOff = 0
	c.limitByCols = nil
	c.unionHasLimit = false
	c.unionLimit = 0
	c.unionHasOffset = false
	c.unionOffset = 0
	return c
}

func (c queryCore) withSettings(kvs ...SettingKV) queryCore {
	out := append([]SettingKV(nil), c.settings...)
	out = append(out, kvs...)
	c.settings = out
	return c
}

func (c queryCore) withExternalTables(exts ...ExternalTableSpec) queryCore {
	out := append([]ExternalTableSpec(nil), c.externalTables...)
	out = append(out, exts...)
	c.externalTables = out
	return c
}

func (c queryCore) withFormat(fmtName string) queryCore { c.format = fmtName; return c }

func (c queryCore) withUnion(op string, other AnyQuery) queryCore {
	out := append([]unionClause(nil), c.unions...)
	out = append(out, unionClause{op: op, query: other})
	c.unions = out
	return c
}

// Query[C] fluent methods.

func (q Query[C]) With(defs ...CTEDef) Query[C]                   { q.core = q.core.withCTEs(defs...); return q }
func (q Query[C]) Distinct() Query[C]                             { q.core = q.core.withDistinct(); return q }
func (q Query[C]) DistinctOn(exprs ...expr.AnyExpr) Query[C]      { q.core = q.core.withDistinctOn(exprs...); return q }
func (q Query[C]) Select(cols ...expr.SelectItem) Query[C]        { q.core = q.core.withSelect(cols...); return q }
func (q Query[C]) ReplaceSelect(cols ...expr.SelectItem) Query[C] { q.core = q.core.withReplaceSelect(cols...); return q }
func (q Query[C]) InnerJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("INNER", rel, on, opts...)
	return q
}
func (q Query[C]) LeftJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("LEFT", rel, on, opts...)
	return q
}
func (q Query[C]) RightJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("RIGHT", rel, on, opts...)
	return q
}
func (q Query[C]) FullJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("FULL OUTER", rel, on, opts...)
	return q
}
func (q Query[C]) CrossJoin(rel ast.RelationSource, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("CROSS", rel, expr.Bool{}, opts...)
	return q
}
func (q Query[C]) AsofJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("ASOF", rel, on, opts...)
	return q
}
func (q Query[C]) AsofLeftJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("ASOF LEFT", rel, on, opts...)
	return q
}
func (q Query[C]) LeftSemiJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("LEFT", rel, on, append([]JoinOption{Semi()}, opts...)...)
	return q
}
func (q Query[C]) LeftAntiJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("LEFT", rel, on, append([]JoinOption{Anti()}, opts...)...)
	return q
}
func (q Query[C]) PasteJoin(rel ast.RelationSource) Query[C] {
	q.core = q.core.addJoin("PASTE", rel, expr.Bool{})
	return q
}
func (q Query[C]) ArrayJoin(items ...ArrayJoinItem) Query[C] {
	q.core = q.core.addArrayJoin(false, items...)
	return q
}
func (q Query[C]) LeftArrayJoin(items ...ArrayJoinItem) Query[C] {
	q.core = q.core.addArrayJoin(true, items...)
	return q
}

// JoinUseDefaults explicitly forces `join_use_nulls = 0` on outer joins, opting into
// ClickHouse's zero-overhead default-value outer-join semantics without NullBarrier wrappers.
func (q Query[C]) JoinUseDefaults() Query[C]                        { q.core = q.core.withJoinUseDefaults(); return q }
func (q Query[C]) Where(preds ...expr.Bool) Query[C]                { q.core = q.core.withWhere(preds...); return q }
func (q Query[C]) GroupBy(cols ...expr.GroupItem) Query[C]          { q.core = q.core.withGroupBy(cols...); return q }
func (q Query[C]) GroupByAll() Query[C]                             { q.core = q.core.withGroupByAll(); return q }
func (q Query[C]) WithTotals() Query[C]                             { q.core = q.core.withTotalsClause(); return q }
func (q Query[C]) Having(preds ...expr.Bool) Query[C]               { q.core = q.core.withHaving(preds...); return q }
func (q Query[C]) Window(name string, spec expr.WindowSpec) Query[C] { q.core = q.core.withWindow(name, spec); return q }
func (q Query[C]) Qualify(preds ...expr.Bool) Query[C]              { q.core = q.core.withQualify(preds...); return q }
func (q Query[C]) OrderBy(orders ...expr.Order) Query[C]            { q.core = q.core.withOrderBy(orders...); return q }
func (q Query[C]) OrderByAll() Query[C]                             { q.core = q.core.withOrderByAll(); return q }
func (q Query[C]) Interpolate(items ...InterpolateItem) Query[C]    { q.core = q.core.withInterpolate(items...); return q }
func (q Query[C]) LimitBy(n uint64, cols ...expr.AnyExpr) Query[C]  { q.core = q.core.withLimitBy(n, 0, cols...); return q }
func (q Query[C]) LimitByOffset(n, off uint64, cols ...expr.AnyExpr) Query[C] {
	q.core = q.core.withLimitBy(n, off, cols...)
	return q
}
func (q Query[C]) Limit(n uint64) Query[C]                             { q.core = q.core.withLimit(n); return q }
func (q Query[C]) Offset(n uint64) Query[C]                            { q.core = q.core.withOffset(n); return q }
func (q Query[C]) ClearPagination() Query[C]                           { q.core = q.core.withClearPagination(); return q }
func (q Query[C]) Settings(kvs ...SettingKV) Query[C]                  { q.core = q.core.withSettings(kvs...); return q }
func (q Query[C]) ExternalTables(exts ...ExternalTableSpec) Query[C]   { q.core = q.core.withExternalTables(exts...); return q }
func (q Query[C]) Format(fmtName string) Query[C]                      { q.core = q.core.withFormat(fmtName); return q }
func (q Query[C]) UnionAll(other AnyQuery) Query[C]                    { q.core = q.core.withUnion("UNION ALL", other); return q }
func (q Query[C]) UnionDistinct(other AnyQuery) Query[C] {
	q.core = q.core.withUnion("UNION DISTINCT", other)
	return q
}

// Builder fluent methods (non-generic, for query.Mod helpers).

func (b Builder) Distinct() Builder                               { b.core = b.core.withDistinct(); return b }
func (b Builder) DistinctOn(exprs ...expr.AnyExpr) Builder        { b.core = b.core.withDistinctOn(exprs...); return b }
func (b Builder) Select(cols ...expr.SelectItem) Builder          { b.core = b.core.withSelect(cols...); return b }
func (b Builder) ReplaceSelect(cols ...expr.SelectItem) Builder   { b.core = b.core.withReplaceSelect(cols...); return b }
func (b Builder) Where(preds ...expr.Bool) Builder                { b.core = b.core.withWhere(preds...); return b }
func (b Builder) GroupBy(cols ...expr.GroupItem) Builder          { b.core = b.core.withGroupBy(cols...); return b }
func (b Builder) GroupByAll() Builder                             { b.core = b.core.withGroupByAll(); return b }
func (b Builder) WithTotals() Builder                             { b.core = b.core.withTotalsClause(); return b }
func (b Builder) Having(preds ...expr.Bool) Builder               { b.core = b.core.withHaving(preds...); return b }
func (b Builder) Qualify(preds ...expr.Bool) Builder              { b.core = b.core.withQualify(preds...); return b }
func (b Builder) OrderBy(orders ...expr.Order) Builder            { b.core = b.core.withOrderBy(orders...); return b }
func (b Builder) LimitBy(n uint64, cols ...expr.AnyExpr) Builder  { b.core = b.core.withLimitBy(n, 0, cols...); return b }
func (b Builder) Limit(n uint64) Builder                          { b.core = b.core.withLimit(n); return b }
func (b Builder) Offset(n uint64) Builder                         { b.core = b.core.withOffset(n); return b }
func (b Builder) ClearPagination() Builder                        { b.core = b.core.withClearPagination(); return b }
func (b Builder) Settings(kvs ...SettingKV) Builder               { b.core = b.core.withSettings(kvs...); return b }
func (b Builder) ExternalTables(exts ...ExternalTableSpec) Builder { b.core = b.core.withExternalTables(exts...); return b }
func (b Builder) JoinUseDefaults() Builder                        { b.core = b.core.withJoinUseDefaults(); return b }

func (q Query[C]) ProjectionCount() int            { return len(q.core.projections) }
func (q Query[C]) selectItems() []expr.SelectItem  { return q.core.projections }

// RenderQuery implements ast.QueryNode for subqueries, CTEs, and UNIONs.
func (q Query[C]) RenderQuery(rc *ast.RenderContext, b *strings.Builder) {
	if q.core.err != nil {
		rc.Fail(q.core.err)
		return
	}
	q.core.render(rc, b)
}

// ToSQL compiles Query[C] into an immutable, driver-agnostic CompiledPlan.
func (q Query[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if q.core.err != nil {
		return CompiledPlan{}, q.core.err
	}
	if q.core.format != "" {
		if err := sqllex.ValidateIdentifierRole(q.core.format, "format"); err != nil {
			return CompiledPlan{}, err
		}
	}

	meta := newPlanMeta()
	q.collectPlanMeta(meta, make(map[uint64]bool))
	if err := meta.validate(); err != nil {
		return CompiledPlan{}, err
	}

	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	q.core.render(rc, &b)
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, meta.userSettings)
	if q.core.format != "" {
		b.WriteString(" FORMAT ")
		b.WriteString(q.core.format)
	}
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return CompiledPlan{}, err
	}
	projs := make([]ProjectionMeta, len(q.core.projections))
	caps := meta.requiredCaps
	for i, p := range q.core.projections {
		td := p.TypeDesc()
		projs[i] = ProjectionMeta{
			Name:     exprColName(p),
			Alias:    p.AliasName(),
			Type:     td,
			TypeSQL:  td.Format(),
			Nullable: chtype.IsNullable(td),
			SourceID: exprSourceID(p),
		}
		caps |= capsFromTypeDesc(td)
	}
	if q.core.withTotals {
		caps |= CapTotals
	}
	if len(meta.externalTables) > 0 {
		caps |= CapExternalTables
	}
	if len(rc.Params) > 0 && target.ParamDialect == ParamClickHouseNative {
		caps |= CapNativeParams
	}
	return CompiledPlan{
		Statement:      sqlText,
		OrderedParams:  ConvertParams(rc.Params),
		Projections:    projs,
		ForcedSettings: rc.ForcedSettings,
		UserSettings:   append([]SettingKV(nil), meta.userSettings...),
		RequiredCaps:   caps,
		WithTotals:     q.core.withTotals,
		ExternalTables: append([]ExternalTableSpec(nil), meta.externalTables...),
	}, nil
}

type queryMetaCollector interface {
	collectPlanMeta(dst *planMeta, visited map[uint64]bool)
}

type planMeta struct {
	externalTables []ExternalTableSpec
	extByName      map[string]ExternalTableSpec
	userSettings   []SettingKV
	settingIdx     map[string]int
	requiredCaps   DriverCapabilities
	err            error
}

func newPlanMeta() *planMeta {
	return &planMeta{
		extByName:  make(map[string]ExternalTableSpec),
		settingIdx: make(map[string]int),
	}
}

func (m *planMeta) fail(err error) {
	if m.err == nil && err != nil {
		m.err = err
	}
}

func externalTableEqual(a, b ExternalTableSpec) bool {
	if a.Name != b.Name || a.Format != b.Format || len(a.Columns) != len(b.Columns) || !bytes.Equal(a.Data, b.Data) {
		return false
	}
	for i := range a.Columns {
		if a.Columns[i].Name != b.Columns[i].Name || a.Columns[i].TypeSQL != b.Columns[i].TypeSQL {
			return false
		}
	}
	return true
}

func (m *planMeta) addExternalTables(exts []ExternalTableSpec) {
	for _, ext := range exts {
		if err := validateExternalTable(ext); err != nil {
			m.fail(err)
			return
		}
		if prev, exists := m.extByName[ext.Name]; exists {
			if !externalTableEqual(prev, ext) {
				m.fail(fmt.Errorf("query: conflicting external table definitions for %q", ext.Name))
				return
			}
			continue
		}
		m.extByName[ext.Name] = ext
		m.externalTables = append(m.externalTables, ext)
	}
}

func (m *planMeta) addSettings(kvs []SettingKV) {
	if err := ValidateSettings(kvs); err != nil {
		m.fail(err)
		return
	}
	for _, kv := range kvs {
		if idx, exists := m.settingIdx[kv.Key]; exists {
			m.userSettings[idx].Value = kv.Value
			continue
		}
		m.settingIdx[kv.Key] = len(m.userSettings)
		m.userSettings = append(m.userSettings, kv)
	}
}

func (m *planMeta) validate() error {
	return m.err
}

func collectAnyQueryMeta(q ast.QueryNode, dst *planMeta, visited map[uint64]bool) {
	if q == nil || dst.err != nil {
		return
	}
	if col, ok := q.(queryMetaCollector); ok {
		col.collectPlanMeta(dst, visited)
	}
}

func (q Query[C]) collectPlanMeta(dst *planMeta, visited map[uint64]bool) {
	q.core.collectPlanMeta(dst, visited)
}

func (c queryCore) collectPlanMeta(dst *planMeta, visited map[uint64]bool) {
	if dst.err != nil {
		return
	}
	visitedScalar := make(map[string]bool)
	var visitCTE func(sp cteSpec)
	var scanExprMeta func(ex ast.Expr)
	visitCTE = func(sp cteSpec) {
		if sp.Name == "" || dst.err != nil {
			return
		}
		if sp.SourceID != 0 {
			if visited[sp.SourceID] {
				return
			}
			visited[sp.SourceID] = true
		}
		if sp.Scalar != nil {
			if visitedScalar[sp.Name] {
				return
			}
			visitedScalar[sp.Name] = true
			scanExprMeta(sp.Scalar)
			return
		}
		collectAnyQueryMeta(sp.Query, dst, visited)
	}
	scanExprMeta = func(ex ast.Expr) {
		if ex == nil || dst.err != nil {
			return
		}
		ex.Walk(func(n ast.Expr) bool {
			if dst.err != nil {
				return false
			}
			switch node := n.(type) {
			case ast.ScalarCTERef:
				if sp, ok := node.Def.(cteSpec); ok {
					visitCTE(sp)
				}
			case ast.InSubqueryExpr:
				collectAnyQueryMeta(node.Subquery, dst, visited)
			case ast.ScalarSubqueryExpr:
				collectAnyQueryMeta(node.Subquery, dst, visited)
			}
			return true
		})
	}

	// Collect from child sources first so outer settings override inner settings cleanly.
	for _, d := range c.ctes {
		visitCTE(d.cteNode())
	}
	if c.fromAutoCTE != nil {
		visitCTE(c.fromAutoCTE.cteNode())
	}
	if c.from.Subquery != nil {
		collectAnyQueryMeta(c.from.Subquery, dst, visited)
	}
	scanExprMeta(c.from.TableFunction)
	for _, st := range c.steps {
		if st.autoCTE != nil {
			visitCTE(st.autoCTE.cteNode())
		}
		if st.rel.Subquery != nil {
			collectAnyQueryMeta(st.rel.Subquery, dst, visited)
		}
		scanExprMeta(st.on)
		for _, it := range st.arrayItems {
			scanExprMeta(it.arr)
		}
	}
	for _, p := range c.projections {
		dst.requiredCaps |= capsFromTypeDesc(p.TypeDesc())
		scanExprMeta(p.ExprAST())
	}
	for _, e := range c.distinctOn {
		scanExprMeta(e)
	}
	for _, e := range c.prewheres {
		scanExprMeta(e)
	}
	for _, e := range c.wheres {
		scanExprMeta(e)
	}
	for _, e := range c.groupBy {
		scanExprMeta(e)
	}
	for _, e := range c.havings {
		scanExprMeta(e)
	}
	for _, w := range c.windows {
		for _, p := range w.spec.PartitionBy {
			scanExprMeta(p)
		}
		for _, o := range w.spec.OrderBy {
			scanExprMeta(o.Expr)
		}
		if w.spec.FrameStart != nil {
			scanExprMeta(w.spec.FrameStart.Offset)
		}
		if w.spec.FrameEnd != nil {
			scanExprMeta(w.spec.FrameEnd.Offset)
		}
	}
	for _, e := range c.qualifies {
		scanExprMeta(e)
	}
	for _, o := range c.orderBy {
		scanExprMeta(o.Expr)
	}
	for _, o := range c.unionOrderBy {
		scanExprMeta(o.Expr)
	}
	for _, it := range c.interpolates {
		scanExprMeta(it.expr)
	}
	for _, lb := range c.limitByCols {
		scanExprMeta(lb)
	}
	for _, u := range c.unions {
		collectAnyQueryMeta(u.query, dst, visited)
	}

	if c.withTotals {
		dst.requiredCaps |= CapTotals
	}
	dst.addExternalTables(c.externalTables)
	dst.addSettings(c.settings)
}

func checkNoDDLOnly(rc *ast.RenderContext, ex ast.Expr) {
	if ex == nil || rc.Err != nil {
		return
	}
	ex.Walk(func(n ast.Expr) bool {
		if rc.Err != nil {
			return false
		}
		if col, ok := n.(ast.ColRef); ok && col.DDLOnly {
			rc.Fail(fmt.Errorf("query: EPHEMERAL column %q cannot be selected or filtered", col.Name))
			return false
		}
		return true
	})
}

func (c queryCore) validateNoDDLOnly(rc *ast.RenderContext, ctes []cteSpec) {
	for _, cd := range ctes {
		checkNoDDLOnly(rc, cd.Scalar)
	}
	checkNoDDLOnly(rc, c.from.TableFunction)
	for _, p := range c.projections {
		checkNoDDLOnly(rc, p.ExprAST())
	}
	for _, e := range c.distinctOn {
		checkNoDDLOnly(rc, e)
	}
	for _, st := range c.steps {
		checkNoDDLOnly(rc, st.on)
		for _, it := range st.arrayItems {
			checkNoDDLOnly(rc, it.arr)
		}
	}
	for _, e := range c.prewheres {
		checkNoDDLOnly(rc, e)
	}
	for _, e := range c.wheres {
		checkNoDDLOnly(rc, e)
	}
	for _, e := range c.groupBy {
		checkNoDDLOnly(rc, e)
	}
	for _, e := range c.havings {
		checkNoDDLOnly(rc, e)
	}
	for _, w := range c.windows {
		for _, p := range w.spec.PartitionBy {
			checkNoDDLOnly(rc, p)
		}
		for _, o := range w.spec.OrderBy {
			checkNoDDLOnly(rc, o.Expr)
		}
		if w.spec.FrameStart != nil {
			checkNoDDLOnly(rc, w.spec.FrameStart.Offset)
		}
		if w.spec.FrameEnd != nil {
			checkNoDDLOnly(rc, w.spec.FrameEnd.Offset)
		}
	}
	for _, e := range c.qualifies {
		checkNoDDLOnly(rc, e)
	}
	for _, o := range c.orderBy {
		checkNoDDLOnly(rc, o.Expr)
	}
	for _, o := range c.unionOrderBy {
		checkNoDDLOnly(rc, o.Expr)
	}
	for _, it := range c.interpolates {
		checkNoDDLOnly(rc, it.expr)
	}
	for _, lb := range c.limitByCols {
		checkNoDDLOnly(rc, lb)
	}
}

func (c queryCore) render(rc *ast.RenderContext, b *strings.Builder) {
	restoreScope := rc.SaveAliasScope()
	defer restoreScope()

	if c.distinct && len(c.distinctOn) > 0 {
		rc.Fail(fmt.Errorf("query: cannot combine Distinct() and DistinctOn()"))
		return
	}

	// 1. Validate JOIN strictness and outer-join full-tree nullability.
	c.validateJoins(rc)
	if rc.Err != nil {
		return
	}

	// 2. Collect explicit + auto-hoisted CTEs not already declared in an enclosing WITH scope.
	ctes := c.collectCTEs(rc)
	if rc.Err != nil {
		return
	}

	// 2b. Reject any leaked DDL-only EPHEMERAL column reference across the query tree.
	c.validateNoDDLOnly(rc, ctes)
	if rc.Err != nil {
		return
	}

	if len(ctes) > 0 {
		hasRecursive := false
		var addedNames []string
		for _, cd := range ctes {
			if cd.Recursive {
				hasRecursive = true
			}
			rc.ActiveCTEs[cd.Name] = struct{}{}
			addedNames = append(addedNames, cd.Name)
		}
		defer func() {
			for _, nm := range addedNames {
				delete(rc.ActiveCTEs, nm)
			}
		}()
		if hasRecursive {
			b.WriteString("WITH RECURSIVE ")
		} else {
			b.WriteString("WITH ")
		}
		for i, cd := range ctes {
			if i > 0 {
				b.WriteString(", ")
			}
			if cd.Scalar != nil {
				cd.Scalar.Render(rc, b)
				b.WriteString(" AS ")
				b.WriteString(rc.QuoteIdent(cd.Name))
			} else {
				b.WriteString(rc.QuoteIdent(cd.Name))
				b.WriteString(" AS ")
				if cd.Materialized > 0 {
					rc.ForceSetting("enable_materialized_cte", 1)
					b.WriteString("MATERIALIZED ")
				}
				b.WriteByte('(')
				if cd.Query == nil {
					rc.Fail(fmt.Errorf("query: CTE %q has nil query body", cd.Name))
					return
				}
				cd.Query.RenderQuery(rc, b)
				b.WriteByte(')')
			}
		}
		b.WriteByte(' ')
	}

	// 3. Register SELECT aliases into current scope for automatic alias refs downstream.
	for _, p := range c.projections {
		if a := p.AliasName(); a != "" {
			rc.DeclareAlias(a)
		}
	}

	hasUnionTrailing := len(c.unions) > 0 && (c.unionOrderByAll || len(c.unionOrderBy) > 0 || c.unionHasLimit || c.unionHasOffset)
	if hasUnionTrailing {
		b.WriteString("SELECT * FROM (")
	}

	// 4. SELECT clause.
	b.WriteString("SELECT ")
	if c.distinct {
		b.WriteString("DISTINCT ")
	} else if len(c.distinctOn) > 0 {
		b.WriteString("DISTINCT ON (")
		rc.AliasMode = ast.AliasEmitInner
		for i, e := range c.distinctOn {
			if i > 0 {
				b.WriteString(", ")
			}
			e.Render(rc, b)
		}
		b.WriteString(") ")
	}
	if len(c.projections) == 0 {
		b.WriteByte('*')
	} else {
		rc.AliasMode = ast.AliasEmitDefinition
		for i, p := range c.projections {
			if i > 0 {
				b.WriteString(", ")
			}
			p.ExprAST().Render(rc, b)
		}
	}

	// 5. FROM + unified ordered JOIN / ARRAY JOIN sequence.
	rc.AliasMode = ast.AliasEmitInner
	b.WriteString(" FROM ")
	c.from.Render(rc, b)

	for _, st := range c.steps {
		if st.kind == stepArrayJoin {
			if st.leftArray {
				b.WriteString(" LEFT ARRAY JOIN ")
			} else {
				b.WriteString(" ARRAY JOIN ")
			}
			for i, it := range st.arrayItems {
				if i > 0 {
					b.WriteString(", ")
				}
				it.arr.Render(rc, b)
				if it.alias != "" {
					b.WriteString(" AS ")
					b.WriteString(rc.QuoteIdent(it.alias))
				}
			}
			continue
		}
		b.WriteByte(' ')
		if st.locality != "" {
			b.WriteString(st.locality)
			b.WriteByte(' ')
		}
		if st.strictness != "" {
			b.WriteString(st.strictness)
			b.WriteByte(' ')
		}
		b.WriteString(st.joinType)
		b.WriteString(" JOIN ")
		st.rel.Render(rc, b)
		if len(st.using) > 0 {
			b.WriteString(" USING (")
			for i, col := range st.using {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(rc.QuoteIdent(col))
			}
			b.WriteByte(')')
		} else if st.on != nil {
			b.WriteString(" ON ")
			st.on.Render(rc, b)
		}
	}

	// 6. PREWHERE / WHERE.
	if len(c.prewheres) > 0 {
		b.WriteString(" PREWHERE ")
		renderPredList(rc, b, c.prewheres)
	}
	if len(c.wheres) > 0 {
		b.WriteString(" WHERE ")
		renderPredList(rc, b, c.wheres)
	}

	// 7. Context-aware alias-ref clauses: GROUP BY, HAVING, WINDOW, QUALIFY, ORDER BY, INTERPOLATE, LIMIT BY.
	rc.AliasMode = ast.AliasEmitRefIfDeclared

	if c.groupByAll {
		b.WriteString(" GROUP BY ALL")
		if c.withTotals {
			b.WriteString(" WITH TOTALS")
		}
	} else if len(c.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		renderGroupByItems(rc, b, c.groupBy)
		if c.withTotals {
			b.WriteString(" WITH TOTALS")
		}
	}

	if len(c.havings) > 0 {
		b.WriteString(" HAVING ")
		renderPredList(rc, b, c.havings)
	}

	if len(c.windows) > 0 {
		b.WriteString(" WINDOW ")
		for i, w := range c.windows {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(rc.QuoteIdent(w.name))
			b.WriteString(" AS (")
			w.spec.Render(rc, b)
			b.WriteByte(')')
		}
	}

	if len(c.qualifies) > 0 {
		b.WriteString(" QUALIFY ")
		renderPredList(rc, b, c.qualifies)
	}

	if c.orderByAll {
		b.WriteString(" ORDER BY ALL")
	} else if len(c.orderBy) > 0 {
		b.WriteString(" ORDER BY ")
		for i, o := range c.orderBy {
			if i > 0 {
				b.WriteString(", ")
			}
			o.Render(rc, b)
		}
	}

	if len(c.interpolates) > 0 {
		b.WriteString(" INTERPOLATE (")
		for i, it := range c.interpolates {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(rc.QuoteIdent(it.col))
			if it.expr != nil {
				b.WriteString(" AS ")
				prevUnqual := rc.UnqualifiedCols
				rc.UnqualifiedCols = true
				it.expr.Render(rc, b)
				rc.UnqualifiedCols = prevUnqual
			}
		}
		b.WriteByte(')')
	}

	if c.hasLimitBy {
		if c.limitByOff > 0 {
			fmt.Fprintf(b, " LIMIT %d, %d BY ", c.limitByOff, c.limitByCount)
		} else {
			fmt.Fprintf(b, " LIMIT %d BY ", c.limitByCount)
		}
		for i, col := range c.limitByCols {
			if i > 0 {
				b.WriteString(", ")
			}
			col.Render(rc, b)
		}
	}

	if c.hasLimit {
		fmt.Fprintf(b, " LIMIT %d", c.limit)
	}
	if c.hasOffset {
		fmt.Fprintf(b, " OFFSET %d", c.offset)
	}

	for _, u := range c.unions {
		if u.query == nil {
			rc.Fail(fmt.Errorf("query: %s branch is nil", u.op))
			return
		}
		if len(c.projections) > 0 && u.query.ProjectionCount() > 0 && len(c.projections) != u.query.ProjectionCount() {
			rc.Fail(fmt.Errorf("query: %s branch projection count %d does not match %d", u.op, u.query.ProjectionCount(), len(c.projections)))
			return
		}
		b.WriteByte(' ')
		b.WriteString(u.op)
		b.WriteByte(' ')
		u.query.RenderQuery(rc, b)
	}

	if hasUnionTrailing {
		b.WriteByte(')')
		rc.AliasMode = ast.AliasEmitRefIfDeclared
		prevUnqual := rc.UnqualifiedCols
		rc.UnqualifiedCols = true
		if c.unionOrderByAll {
			b.WriteString(" ORDER BY ALL")
		} else if len(c.unionOrderBy) > 0 {
			b.WriteString(" ORDER BY ")
			for i, o := range c.unionOrderBy {
				if i > 0 {
					b.WriteString(", ")
				}
				o.Render(rc, b)
			}
		}
		rc.UnqualifiedCols = prevUnqual
		if c.unionHasLimit {
			fmt.Fprintf(b, " LIMIT %d", c.unionLimit)
		}
		if c.unionHasOffset {
			fmt.Fprintf(b, " OFFSET %d", c.unionOffset)
		}
	}
}

const maxExpandedGroupingSets = 1024

func renderGroupByItems(rc *ast.RenderContext, b *strings.Builder, items []ast.Expr) {
	hasMod := false
	for _, it := range items {
		if _, ok := it.(groupModExpr); ok {
			hasMod = true
			break
		}
	}
	if !hasMod || len(items) == 1 {
		for i, g := range items {
			if i > 0 {
				b.WriteString(", ")
			}
			g.Render(rc, b)
		}
		return
	}
	// ClickHouse only accepts ROLLUP/CUBE as the sole GROUP BY clause; expand
	// mixed/partial GROUP BY combinations (e.g. GroupBy(a, Rollup(b, c))) into
	// ClickHouse's native GROUPING SETS Cartesian product.
	acc := [][]ast.Expr{{}}
	for _, it := range items {
		var factor [][]ast.Expr
		if gm, ok := it.(groupModExpr); ok {
			var err error
			factor, err = expandGroupModSets(gm)
			if err != nil {
				rc.Fail(err)
				return
			}
		} else {
			factor = [][]ast.Expr{{it}}
		}
		if len(acc)*len(factor) > maxExpandedGroupingSets {
			rc.Fail(fmt.Errorf("query: GROUP BY expansion exceeds %d grouping sets", maxExpandedGroupingSets))
			return
		}
		next := make([][]ast.Expr, 0, len(acc)*len(factor))
		for _, prefix := range acc {
			for _, suffix := range factor {
				combined := make([]ast.Expr, 0, len(prefix)+len(suffix))
				combined = append(combined, prefix...)
				combined = append(combined, suffix...)
				next = append(next, combined)
			}
		}
		acc = next
	}
	groupModExpr{kind: "GROUPING SETS", sets: acc}.Render(rc, b)
}

func expandGroupModSets(gm groupModExpr) ([][]ast.Expr, error) {
	switch gm.kind {
	case "GROUPING SETS":
		if len(gm.sets) == 0 {
			return [][]ast.Expr{{}}, nil
		}
		return gm.sets, nil
	case "ROLLUP":
		var cols []ast.Expr
		if len(gm.sets) > 0 {
			cols = gm.sets[0]
		}
		out := make([][]ast.Expr, 0, len(cols)+1)
		for n := len(cols); n >= 0; n-- {
			out = append(out, cols[:n])
		}
		return out, nil
	case "CUBE":
		var cols []ast.Expr
		if len(gm.sets) > 0 {
			cols = gm.sets[0]
		}
		if len(cols) > 10 {
			return nil, fmt.Errorf("query: partial CUBE with %d columns exceeds max 10 columns", len(cols))
		}
		total := 1 << len(cols)
		out := make([][]ast.Expr, 0, total)
		for mask := total - 1; mask >= 0; mask-- {
			var set []ast.Expr
			for i, col := range cols {
				if mask&(1<<(len(cols)-1-i)) != 0 {
					set = append(set, col)
				}
			}
			out = append(out, set)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("query: unsupported GROUP BY modifier %q", gm.kind)
	}
}

func renderPredList(rc *ast.RenderContext, b *strings.Builder, preds []ast.Expr) {
	if len(preds) == 1 {
		preds[0].Render(rc, b)
		return
	}
	for i, p := range preds {
		if i > 0 {
			b.WriteString(" AND ")
		}
		b.WriteByte('(')
		p.Render(rc, b)
		b.WriteByte(')')
	}
}

func (c queryCore) collectCTEs(rc *ast.RenderContext) []cteSpec {
	seen := make(map[string]struct{})
	visiting := make(map[string]bool)
	var out []cteSpec
	var add func(sp cteSpec)
	var scanExpr func(ex ast.Expr)

	add = func(sp cteSpec) {
		if sp.Name == "" || rc.Err != nil {
			return
		}
		if _, active := rc.ActiveCTEs[sp.Name]; active {
			return
		}
		if _, dup := seen[sp.Name]; dup {
			return
		}
		if visiting[sp.Name] {
			rc.Fail(fmt.Errorf("query: cyclic ScalarCTE dependency involving %q", sp.Name))
			return
		}
		visiting[sp.Name] = true
		if sp.Scalar != nil {
			scanExpr(sp.Scalar)
		}
		delete(visiting, sp.Name)
		if rc.Err != nil {
			return
		}
		seen[sp.Name] = struct{}{}
		out = append(out, sp)
	}
	// Auto-hoist any ScalarCTERef referenced anywhere in the query expressions,
	// recursively emitting transitive ScalarCTE dependencies in topological order.
	scanExpr = func(ex ast.Expr) {
		if ex == nil || rc.Err != nil {
			return
		}
		ex.Walk(func(n ast.Expr) bool {
			if rc.Err != nil {
				return false
			}
			if sc, ok := n.(ast.ScalarCTERef); ok {
				if sp, ok := sc.Def.(cteSpec); ok {
					add(sp)
				}
			}
			return true
		})
	}

	for _, d := range c.ctes {
		add(d.cteNode())
	}
	if c.fromAutoCTE != nil {
		add(c.fromAutoCTE.cteNode())
	}
	for _, st := range c.steps {
		if st.autoCTE != nil {
			add(st.autoCTE.cteNode())
		}
	}
	scanExpr(c.from.TableFunction)
	for _, p := range c.projections {
		scanExpr(p.ExprAST())
	}
	for _, e := range c.distinctOn {
		scanExpr(e)
	}
	for _, e := range c.prewheres {
		scanExpr(e)
	}
	for _, e := range c.wheres {
		scanExpr(e)
	}
	for _, e := range c.groupBy {
		scanExpr(e)
	}
	for _, e := range c.havings {
		scanExpr(e)
	}
	for _, w := range c.windows {
		for _, p := range w.spec.PartitionBy {
			scanExpr(p)
		}
		for _, o := range w.spec.OrderBy {
			scanExpr(o.Expr)
		}
		if w.spec.FrameStart != nil {
			scanExpr(w.spec.FrameStart.Offset)
		}
		if w.spec.FrameEnd != nil {
			scanExpr(w.spec.FrameEnd.Offset)
		}
	}
	for _, e := range c.qualifies {
		scanExpr(e)
	}
	for _, o := range c.orderBy {
		scanExpr(o.Expr)
	}
	for _, o := range c.unionOrderBy {
		scanExpr(o.Expr)
	}
	for _, it := range c.interpolates {
		scanExpr(it.expr)
	}
	for _, lb := range c.limitByCols {
		scanExpr(lb)
	}
	for _, st := range c.steps {
		scanExpr(st.on)
		for _, it := range st.arrayItems {
			scanExpr(it.arr)
		}
	}
	return out
}

type fullJoinPair struct {
	left  map[uint64]struct{}
	right uint64
}

func isOuterJoinNonNullableCompound(d chtype.TypeDesc) bool {
	if !d.Valid() {
		return false
	}
	switch chtype.UnwrapStorage(d).Kind() {
	case chtype.Array, chtype.Map, chtype.Tuple, chtype.Nested, chtype.Dynamic, chtype.Variant, chtype.JSON, chtype.Geometry:
		return true
	default:
		return false
	}
}

func analyzeBarrierArg(ex ast.Expr, nullableSources map[uint64]string, fullPairs []fullJoinPair) (nullableSrcs map[uint64]struct{}, intrinsicNull bool) {
	if ex == nil {
		return nil, true
	}
	ex.Walk(func(n ast.Expr) bool {
		switch node := n.(type) {
		case ast.LiftedNullExpr:
			intrinsicNull = true
			return false
		case ast.UnaryExpr:
			if node.Op == "IS NULL" || node.Op == "IS NOT NULL" {
				return false
			}
		case ast.FuncExpr:
			if node.Name == "isNull" || node.Name == "isNotNull" {
				return false
			}
			if node.NullBarrier {
				if isSafeNullBarrier(node, nullableSources, fullPairs) {
					return false
				}
			}
		case ast.RawTokenExpr:
			if strings.EqualFold(strings.TrimSpace(node.Token), "NULL") {
				intrinsicNull = true
			}
		case ast.ParamExpr:
			if node.Value == nil || chtype.IsNullable(node.Type) {
				intrinsicNull = true
			}
		case ast.LiteralExpr:
			if node.Value == nil || chtype.IsNullable(node.Type) {
				intrinsicNull = true
			}
		case ast.ColRef:
			if _, isNullableSide := nullableSources[node.SourceID]; isNullableSide && !chtype.IsNullable(node.Type) && !isOuterJoinNonNullableCompound(node.Type) {
				if nullableSrcs == nil {
					nullableSrcs = make(map[uint64]struct{})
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
	if fn.Name == "isNull" || fn.Name == "isNotNull" {
		return true
	}
	if len(fn.Args) == 0 {
		return false
	}
	type argSummary struct {
		srcs          map[uint64]struct{}
		intrinsicNull bool
	}
	summaries := make([]argSummary, len(fn.Args))
	for i, arg := range fn.Args {
		srcs, intr := analyzeBarrierArg(arg, nullableSources, fullPairs)
		if !intr && len(srcs) == 0 {
			return true
		}
		summaries[i] = argSummary{srcs: srcs, intrinsicNull: intr}
	}
	// Check FULL OUTER JOIN complementary pair: in `L FULL OUTER JOIN R`, at least
	// one of L or R is non-null in every row, so `coalesce(L.col, R.col)` is sound.
	for _, fp := range fullPairs {
		hasLeftOnly := false
		hasRightOnly := false
		for _, s := range summaries {
			if s.intrinsicNull || len(s.srcs) == 0 {
				continue
			}
			allLeft := true
			allRight := true
			for id := range s.srcs {
				if _, ok := fp.left[id]; !ok {
					allLeft = false
				}
				if id != fp.right {
					allRight = false
				}
			}
			if allLeft {
				hasLeftOnly = true
			}
			if allRight {
				hasRightOnly = true
			}
		}
		if hasLeftOnly && hasRightOnly {
			return true
		}
	}
	return false
}

func (c queryCore) validateJoins(rc *ast.RenderContext) {
	nullableSources := make(map[uint64]string)
	leftSources := make(map[uint64]string)
	if c.from.SourceID != 0 {
		leftSources[c.from.SourceID] = c.from.RefName()
	}
	var fullPairs []fullJoinPair

	hasOuterJoin := false
	for _, st := range c.steps {
		if st.kind != stepJoin {
			continue
		}
		if st.on != nil && len(st.using) > 0 {
			rc.Fail(fmt.Errorf("query: JOIN on %q cannot specify both ON and USING", st.rel.RefName()))
			return
		}
		if (st.strictness == "SEMI" || st.strictness == "ANTI") && st.joinType != "LEFT" && st.joinType != "RIGHT" {
			rc.Fail(fmt.Errorf("query: %s %s JOIN is invalid in ClickHouse (SEMI/ANTI require LEFT or RIGHT)", st.strictness, st.joinType))
			return
		}

		isSemiAnti := st.strictness == "SEMI" || st.strictness == "ANTI"
		if !isSemiAnti {
			switch st.joinType {
			case "LEFT", "ASOF LEFT":
				hasOuterJoin = true
				if !c.joinUseDefaults && st.rel.SourceID != 0 {
					nullableSources[st.rel.SourceID] = st.rel.RefName()
				}
			case "RIGHT":
				hasOuterJoin = true
				fullPairs = nil
				if !c.joinUseDefaults {
					for id, nm := range leftSources {
						nullableSources[id] = nm
					}
				}
			case "FULL OUTER":
				hasOuterJoin = true
				fullPairs = nil
				if !c.joinUseDefaults {
					nonNullLeft := make(map[uint64]struct{})
					for id, nm := range leftSources {
						if _, alreadyNull := nullableSources[id]; !alreadyNull {
							nonNullLeft[id] = struct{}{}
						}
						nullableSources[id] = nm
					}
					if st.rel.SourceID != 0 {
						nullableSources[st.rel.SourceID] = st.rel.RefName()
						if len(nonNullLeft) > 0 {
							fullPairs = append(fullPairs, fullJoinPair{left: nonNullLeft, right: st.rel.SourceID})
						}
					}
				}
			}
		}
		if st.rel.SourceID != 0 {
			leftSources[st.rel.SourceID] = st.rel.RefName()
		}
	}

	if hasOuterJoin {
		if c.joinUseDefaults {
			// Explicitly emit join_use_nulls = 0 so server profiles with join_use_nulls = 1
			// cannot silently break non-nullable decoding.
			rc.ForceSetting("join_use_nulls", 0)
			return
		}
		rc.ForceSetting("join_use_nulls", 1)
	}

	if len(nullableSources) == 0 {
		return
	}

	// Full-tree AST nullability check across every non-ON clause.
	checkTree := func(ex ast.Expr) {
		if ex == nil || rc.Err != nil {
			return
		}
		ex.Walk(func(n ast.Expr) bool {
			if rc.Err != nil {
				return false
			}
			switch node := n.(type) {
			case ast.LiftedNullExpr:
				return false
			case ast.FuncExpr:
				if node.Name == "isNull" || node.Name == "isNotNull" {
					return false
				}
				if node.NullBarrier {
					if isSafeNullBarrier(node, nullableSources, fullPairs) {
						return false
					}
				}
			case ast.UnaryExpr:
				if node.Op == "IS NULL" || node.Op == "IS NOT NULL" {
					return false
				}
			case ast.ColRef:
				if srcName, isNullableSide := nullableSources[node.SourceID]; isNullableSide && !chtype.IsNullable(node.Type) && !isOuterJoinNonNullableCompound(node.Type) {
					rc.Fail(fmt.Errorf("query: outer-join column %s.%s can be NULL under join_use_nulls=1; wrap with expr.IfNull / expr.Nullable / expr.Coalesce or call .JoinUseDefaults()", srcName, node.Name))
					return false
				}
			}
			return true
		})
	}

	for _, p := range c.projections {
		checkTree(p.ExprAST())
	}
	for _, d := range c.distinctOn {
		checkTree(d)
	}
	for _, w := range c.wheres {
		checkTree(w)
	}
	for _, g := range c.groupBy {
		checkTree(g)
	}
	for _, h := range c.havings {
		checkTree(h)
	}
	for _, qf := range c.qualifies {
		checkTree(qf)
	}
	for _, o := range c.orderBy {
		checkTree(o.Expr)
	}
	for _, lb := range c.limitByCols {
		checkTree(lb)
	}
	for _, it := range c.interpolates {
		checkTree(it.expr)
	}
	for _, nw := range c.windows {
		for _, p := range nw.spec.PartitionBy {
			checkTree(p)
		}
		for _, o := range nw.spec.OrderBy {
			checkTree(o.Expr)
		}
		if nw.spec.FrameStart != nil {
			checkTree(nw.spec.FrameStart.Offset)
		}
		if nw.spec.FrameEnd != nil {
			checkTree(nw.spec.FrameEnd.Offset)
		}
	}
}
